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
// one sensor beyond its limit: the unique index of open alerts (000140, by
// sensor since 000232) and the ON CONFLICT insert leave exactly one open alert
// and no evaluation fails.
func TestQMACMMSAlertDedupeConcurrent(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	sensor, err := h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{
		CompanyID: f.CompanyID, AssetID: f.AssetID, SensorCode: "QMA-DEDUPE-" + f.Suffix, SensorType: "TEMPERATURE",
	}, f.AdminID)
	require.NoError(t, err)
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{
		CompanyID: f.CompanyID, SensorID: sensor.ID, Value: 1001,
	}, f.AdminID)
	require.NoError(t, err)
	// Behind the back of the service, which would raise the alert with the limit.
	_, err = p.Exec(ctx, `UPDATE cmms_iot_sensors SET alarm_high=1000 WHERE id=$1`, sensor.ID)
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
		WHERE company_id=$1 AND asset_id=$2 AND sensor_id=$3 AND resolved_at IS NULL`,
		f.CompanyID, f.AssetID, sensor.ID), "one open alert")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor.ID), "no extra rows")

	// A direct second insert for the same sensor is refused.
	_, err = p.Exec(ctx, `INSERT INTO cmms_predictive_alerts(company_id,asset_id,sensor_id,severity,description) VALUES($1,$2,$3,'CRITICAL','QMA duplicate')`, f.CompanyID, f.AssetID, sensor.ID)
	require.ErrorContains(t, err, "uq_cmms_sensor_alert_open")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_predictive_alerts WHERE sensor_id=$1`, sensor.ID))
}
