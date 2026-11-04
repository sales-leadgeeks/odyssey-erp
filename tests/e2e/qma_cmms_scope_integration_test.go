//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
)

// TestQMACMMSScopeByIdRoutes opens every CMMS by-id route with a row of the
// active company (found) and a row of another company (not found), and checks
// that rows of another company that point at our asset or work order are not
// listed on our pages.
func TestQMACMMSScopeByIdRoutes(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	today := time.Now().UTC().Format("2006-01-02")

	foreignCompanyID, foreignAssetID := h.foreignCompany()

	// Assets.
	require.Equal(t, http.StatusOK, h.get(fmt.Sprintf("/cmms/assets/%d", f.AssetID)).status, "own asset")
	foreignAsset := h.get(fmt.Sprintf("/cmms/assets/%d", foreignAssetID))
	require.Equal(t, http.StatusNotFound, foreignAsset.status, "foreign asset")
	require.NotContains(t, string(foreignAsset.body), "RC11 foreign pump")

	// Meter readings: our page lists only readings of our asset.
	ownReadings := fmt.Sprintf("/cmms/assets/%d/meter-readings", f.AssetID)
	_, err := p.Exec(ctx, `INSERT INTO meter_readings(asset_id,reading_type,value,reading_date,entered_by,notes)
		VALUES($1,'HOURS',7,$2::date,$3,'QMA own reading'), ($4,'HOURS',8,$2::date,$3,'QMA foreign reading')`,
		f.AssetID, today, f.AdminID, foreignAssetID)
	require.NoError(t, err)
	own := h.get(ownReadings)
	require.Equal(t, http.StatusOK, own.status, "own meter readings")
	require.Contains(t, string(own.body), "QMA own reading")
	require.NotContains(t, string(own.body), "QMA foreign reading")
	require.Equal(t, http.StatusNotFound, h.get(fmt.Sprintf("/cmms/assets/%d/meter-readings", foreignAssetID)).status, "foreign meter readings")

	// PM schedules.
	var ownSchedID, foreignSchedID, strayID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA own PM','DAILY',1,$3::date + 30,true) RETURNING id`, f.CompanyID, f.AssetID, today).Scan(&ownSchedID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA foreign PM','DAILY',1,$3::date + 30,true) RETURNING id`, foreignCompanyID, foreignAssetID, today).Scan(&foreignSchedID))
	// A schedule of another company that points at our asset (possible while
	// the schema has single-column foreign keys) is not ours to list.
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA stray foreign PM','DAILY',1,$3::date + 30,true) RETURNING id`, foreignCompanyID, f.AssetID, today).Scan(&strayID))

	ownSched := h.get(fmt.Sprintf("/cmms/pm-schedules/%d", ownSchedID))
	require.Equal(t, http.StatusOK, ownSched.status, "own PM schedule")
	require.Contains(t, string(ownSched.body), "QMA own PM")
	for _, id := range []int64{foreignSchedID, strayID} {
		res := h.get(fmt.Sprintf("/cmms/pm-schedules/%d", id))
		require.Equal(t, http.StatusNotFound, res.status, "foreign PM schedule %d", id)
		require.NotContains(t, string(res.body), "foreign PM")
	}
	// The asset page and the schedule list load schedules per asset through
	// ListPMSchedules; only our schedule is returned for our asset.
	schedules, err := h.svc.ListPMSchedules(ctx, f.CompanyID, f.AssetID)
	require.NoError(t, err)
	var ids []int64
	for _, s := range schedules {
		ids = append(ids, s.ID)
	}
	require.Equal(t, []int64{ownSchedID}, ids, "a foreign schedule on our asset is listed")
	foreignOnly, err := h.svc.ListPMSchedules(ctx, f.CompanyID, foreignAssetID)
	require.NoError(t, err)
	require.Empty(t, foreignOnly)
	for _, path := range []string{fmt.Sprintf("/cmms/assets/%d", f.AssetID), "/cmms/pm-schedules"} {
		page := h.get(path)
		require.Equal(t, http.StatusOK, page.status, path)
		require.NotContains(t, string(page.body), "foreign PM", path)
	}

	// Work-order spare parts: list (detail page), add, issue.
	workID := h.createWorkOrder("QMA scope " + f.Suffix)
	workPath := fmt.Sprintf("/cmms/work-orders/%d", workID)
	h.requireFlash(h.post(workPath+"/status", workPath, url.Values{"status": {"IN_PROGRESS"}}), "success")
	spareID := h.createSparePart("QMA-SPARE-" + f.Suffix)
	h.requireFlash(h.post(workPath+"/spare-parts", workPath, url.Values{
		"spare_part_id": {strconv.FormatInt(spareID, 10)}, "quantity": {"1"}, "unit_cost": {"2"},
	}), "success")
	var usageID int64
	require.NoError(t, p.QueryRow(ctx, `SELECT id FROM work_order_spare_parts WHERE work_order_id=$1 ORDER BY id DESC LIMIT 1`, workID).Scan(&usageID))
	require.Equal(t, http.StatusOK, h.get(workPath).status, "own work order with spare parts")
	h.requireFlash(h.post(fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", usageID), workPath, nil), "success")

	foreignWorkID := h.foreignWorkOrder("IN_PROGRESS")
	foreignWorkPath := fmt.Sprintf("/cmms/work-orders/%d", foreignWorkID)
	var foreignSpareID, foreignUsageID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO spare_parts(company_id,code,name) VALUES($1,$2,'QMA foreign spare') RETURNING id`, foreignCompanyID, "QMA-SP-O-"+f.Suffix).Scan(&foreignSpareID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO work_order_spare_parts(work_order_id,spare_part_id,quantity) VALUES($1,$2,1) RETURNING id`, foreignWorkID, foreignSpareID).Scan(&foreignUsageID))

	require.Equal(t, http.StatusNotFound, h.get(foreignWorkPath).status, "foreign work order spare parts list")
	h.requireFlash(h.post(foreignWorkPath+"/spare-parts", workPath, url.Values{"spare_part_id": {strconv.FormatInt(spareID, 10)}, "quantity": {"1"}}), "danger")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_order_spare_parts WHERE work_order_id=$1`, foreignWorkID))
	h.requireFlash(h.post(workPath+"/spare-parts", workPath, url.Values{"spare_part_id": {strconv.FormatInt(foreignSpareID, 10)}, "quantity": {"1"}}), "danger")
	require.Zero(t, h.count(`SELECT COUNT(*) FROM work_order_spare_parts WHERE work_order_id=$1 AND spare_part_id=$2`, workID, foreignSpareID))
	h.requireFlash(h.post(fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", foreignUsageID), workPath, nil), "danger")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_order_spare_parts WHERE id=$1 AND issued_at IS NULL`, foreignUsageID))

	// IoT readings are stored only for a sensor of the reading's company.
	sensor, err := h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{CompanyID: f.CompanyID, AssetID: f.AssetID, SensorCode: "QMA-S-" + f.Suffix, SensorType: "TEMP"})
	require.NoError(t, err)
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{CompanyID: foreignCompanyID, SensorID: sensor.ID, Value: 5})
	require.ErrorIs(t, err, cmms.ErrIoTSensorNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=$1`, sensor.ID))
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{CompanyID: f.CompanyID, SensorID: sensor.ID, Value: 5})
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=$1`, sensor.ID))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_iot_sensors WHERE id=$1 AND last_reading_value=5`, sensor.ID))
	_, err = h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{CompanyID: f.CompanyID, AssetID: foreignAssetID, SensorCode: "QMA-S-O-" + f.Suffix})
	require.Error(t, err)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM cmms_iot_sensors WHERE asset_id=$1`, foreignAssetID))
}
