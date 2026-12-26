//go:build integration

package e2e

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
)

// TestQMACMMSTelemetryAudited checks that registering an IoT sensor, setting
// its limits, creating a predictive model and dealing with an alert each write
// one audit_logs row carrying the actor. Readings, and the alerts that they
// raise, are measurements and write none: a sensor would flood the trail.
func TestQMACMMSTelemetryAudited(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	key := func(id int64) string { return strconv.FormatInt(id, 10) }
	audited := func(entity, action string, id int64) int {
		return h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1 AND action=$2 AND entity_id=$3 AND actor_id=$4`,
			entity, action, key(id), f.AdminID)
	}

	assetType := h.str(`SELECT asset_type FROM assets WHERE id=$1 AND company_id=$2`, f.AssetID, f.CompanyID)
	model, err := h.svc.CreatePredictiveModel(ctx, cmms.PredictiveModel{
		CompanyID: f.CompanyID, AssetType: assetType, ModelName: "QMA audit " + f.Suffix, Version: "1", Accuracy: 0.9, IsActive: true,
	}, f.AdminID)
	require.NoError(t, err)
	require.Equal(t, 1, audited(cmms.AuditEntityPredictiveModel, "create", model.ID), "predictive model audited")

	sensor, err := h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{
		CompanyID: f.CompanyID, AssetID: f.AssetID, SensorCode: "QMA-AUDIT-" + f.Suffix, SensorType: "TEMPERATURE",
	}, f.AdminID)
	require.NoError(t, err)
	require.Equal(t, 1, audited(cmms.AuditEntityIoTSensor, "create", sensor.ID), "IoT sensor audited")

	limit := 1000.0
	require.NoError(t, h.svc.SetLimits(ctx, f.CompanyID, sensor.ID, f.AdminID, "", cmms.Limits{AlarmHigh: &limit}))
	require.Equal(t, 1, audited(cmms.AuditEntityIoTSensor, "limits", sensor.ID), "limits audited")

	before := h.count(`SELECT COUNT(*) FROM audit_logs`)
	reading, err := h.svc.RecordIoTReading(ctx, cmms.IoTReading{CompanyID: f.CompanyID, SensorID: sensor.ID, Value: limit + 1}, f.AdminID)
	require.NoError(t, err)
	require.NotZero(t, reading.ID)
	var alertID int64
	require.NoError(t, p.QueryRow(ctx, `SELECT id FROM cmms_predictive_alerts WHERE sensor_id=$1 AND resolved_at IS NULL`, sensor.ID).Scan(&alertID), "alert opened for the sensor")

	// An evaluation finds the alert already open.
	alerts, err := h.svc.EvaluatePredictiveAlertsBatch(ctx, f.CompanyID, f.AdminID)
	require.NoError(t, err)
	require.Empty(t, alerts)
	require.Equal(t, before, h.count(`SELECT COUNT(*) FROM audit_logs`), "measurements are no changes that somebody makes")

	_, err = h.svc.ResolveAlert(ctx, f.CompanyID, alertID, f.AdminID, false)
	require.NoError(t, err)
	require.Equal(t, 1, audited(cmms.AuditEntityPredictiveAlert, "resolve", alertID), "dealing with the alert audited")
}
