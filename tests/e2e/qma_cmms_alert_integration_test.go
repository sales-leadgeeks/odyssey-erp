//go:build integration

package e2e

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
)

// TestQMACMMSAlertDedupeConcurrent runs eight batch evaluations at once for
// one sensor over the threshold: the open-alert unique index (000140) and the
// ON CONFLICT insert leave exactly one open alert and no evaluation fails.
func TestQMACMMSAlertDedupeConcurrent(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	assetType := h.str(`SELECT asset_type FROM assets WHERE id=$1 AND company_id=$2`, f.AssetID, f.CompanyID)
	model, err := h.svc.CreatePredictiveModel(ctx, cmms.PredictiveModel{
		CompanyID: f.CompanyID, AssetType: assetType, ModelName: "QMA dedupe " + f.Suffix, Version: "1", Accuracy: 0.9, IsActive: true,
	}, f.AdminID)
	require.NoError(t, err)
	sensor, err := h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{
		CompanyID: f.CompanyID, AssetID: f.AssetID, SensorCode: "QMA-DEDUPE-" + f.Suffix, SensorType: "TEMPERATURE",
	}, f.AdminID)
	require.NoError(t, err)
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{
		CompanyID: f.CompanyID, SensorID: sensor.ID, Value: cmms.DefaultPredictiveThreshold + 1,
	}, f.AdminID)
	require.NoError(t, err)

	const workers = 8
	// Open the connections up front so the evaluations start together instead
	// of being staggered by connection setup.
	if p.Config().MaxConns < workers {
		t.Fatalf("pool max conns %d < %d workers", p.Config().MaxConns, workers)
	}
	conns := make([]*pgxpool.Conn, 0, workers)
	for i := 0; i < workers; i++ {
		c, err := p.Acquire(ctx)
		require.NoError(t, err)
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, workers)
		made  = make([]int, workers)
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			alerts, err := h.svc.EvaluatePredictiveAlertsBatch(ctx, f.CompanyID, f.AdminID)
			errs[i] = err
			for _, a := range alerts {
				if a.SensorID != nil && *a.SensorID == sensor.ID {
					made[i]++
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()

	total := 0
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i], "evaluation %d", i)
		total += made[i]
	}
	require.Equal(t, 1, total, "exactly one evaluation reports the new alert")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_predictive_alerts
		WHERE company_id=$1 AND asset_id=$2 AND sensor_id=$3 AND model_id=$4 AND resolved_at IS NULL`,
		f.CompanyID, f.AssetID, sensor.ID, model.ID), "one open alert")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor.ID), "no extra rows")

	// A direct second insert for the same sensor and model is refused.
	id, err := cmms.NewRepository(p).CreatePredictiveAlert(ctx, cmms.PredictiveAlert{
		CompanyID: f.CompanyID, AssetID: f.AssetID, SensorID: &sensor.ID, ModelID: &model.ID,
		Severity: "CRITICAL", Description: "QMA duplicate",
	})
	require.ErrorIs(t, err, cmms.ErrPredictiveAlertExists)
	require.Zero(t, id)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor.ID))
}
