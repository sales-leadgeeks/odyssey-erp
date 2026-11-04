//go:build integration

package e2e

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
)

// TestQMACMMSTelemetryAudited checks that registering an IoT sensor,
// recording an IoT reading, creating a predictive model and opening a
// predictive alert each write one audit_logs row carrying the actor.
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

	reading, err := h.svc.RecordIoTReading(ctx, cmms.IoTReading{
		CompanyID: f.CompanyID, SensorID: sensor.ID, Value: cmms.DefaultPredictiveThreshold + 1,
	}, f.AdminID)
	require.NoError(t, err)
	require.Equal(t, 1, audited(cmms.AuditEntityIoTReading, "create", reading.ID), "IoT reading audited")

	before := h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1`, cmms.AuditEntityPredictiveAlert)
	alerts, err := h.svc.EvaluatePredictiveAlertsBatch(ctx, f.CompanyID, f.AdminID)
	require.NoError(t, err)
	var alertID int64
	for _, a := range alerts {
		if a.SensorID != nil && *a.SensorID == sensor.ID {
			alertID = a.ID
		}
	}
	require.NotZero(t, alertID, "alert opened for the sensor")
	require.Equal(t, 1, audited(cmms.AuditEntityPredictiveAlert, "create", alertID), "predictive alert audited")

	// A second evaluation finds the alert already open and writes no audit row.
	_, err = h.svc.EvaluatePredictiveAlertsBatch(ctx, f.CompanyID, f.AdminID)
	require.NoError(t, err)
	require.Equal(t, before+len(alerts), h.count(`SELECT COUNT(*) FROM audit_logs WHERE entity=$1`, cmms.AuditEntityPredictiveAlert))
}
