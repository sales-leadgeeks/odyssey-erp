//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestQMACMMSScopeByIdRoutes opens every CMMS by-id route with a row of the
// active company (found) and a row of another company (not found), and checks
// that rows of another company that point at our asset or work order are not
// listed on our pages.
func TestQMACMMSScopeByIdRoutes(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()
	today := shared.BusinessToday().Format("2006-01-02")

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
	var ownSchedID, foreignSchedID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA own PM','DAILY',1,$3::date + 30,true) RETURNING id`, f.CompanyID, f.AssetID, today).Scan(&ownSchedID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA foreign PM','DAILY',1,$3::date + 30,true) RETURNING id`, foreignCompanyID, foreignAssetID, today).Scan(&foreignSchedID))
	// A schedule of another company that points at our asset cannot exist:
	// the composite foreign key of migration 000138 refuses it.
	_, err = p.Exec(ctx, `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active)
		VALUES($1,$2,'QMA stray foreign PM','DAILY',1,$3::date + 30,true)`, foreignCompanyID, f.AssetID, today)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "a foreign schedule on our asset was accepted")
	require.Equal(t, "23503", pgErr.Code, pgErr.Message)

	ownSched := h.get(fmt.Sprintf("/cmms/pm-schedules/%d", ownSchedID))
	require.Equal(t, http.StatusOK, ownSched.status, "own PM schedule")
	require.Contains(t, string(ownSched.body), "QMA own PM")
	foreignSched := h.get(fmt.Sprintf("/cmms/pm-schedules/%d", foreignSchedID))
	require.Equal(t, http.StatusNotFound, foreignSched.status, "foreign PM schedule")
	require.NotContains(t, string(foreignSched.body), "foreign PM")
	// The asset page and the schedule list load schedules per asset through
	// ListPMSchedules; only our schedule is returned for our asset.
	schedules, err := h.svc.ListPMSchedules(ctx, f.CompanyID, f.AssetID)
	require.NoError(t, err)
	var ids []int64
	for _, s := range schedules {
		ids = append(ids, s.ID)
	}
	require.Equal(t, []int64{ownSchedID}, ids, "a schedule of another company is listed")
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
	sensor, err := h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{CompanyID: f.CompanyID, AssetID: f.AssetID, SensorCode: "QMA-S-" + f.Suffix, SensorType: "TEMP"}, f.AdminID)
	require.NoError(t, err)
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{CompanyID: foreignCompanyID, SensorID: sensor.ID, Value: 5}, f.AdminID)
	require.ErrorIs(t, err, cmms.ErrIoTSensorNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=$1`, sensor.ID))
	_, err = h.svc.RecordIoTReading(ctx, cmms.IoTReading{CompanyID: f.CompanyID, SensorID: sensor.ID, Value: 5}, f.AdminID)
	require.NoError(t, err)
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_iot_readings WHERE sensor_id=$1`, sensor.ID))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM cmms_iot_sensors WHERE id=$1 AND last_reading_value=5`, sensor.ID))
	_, err = h.svc.RegisterIoTSensor(ctx, cmms.IoTSensor{CompanyID: f.CompanyID, AssetID: foreignAssetID, SensorCode: "QMA-S-O-" + f.Suffix}, f.AdminID)
	require.Error(t, err)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM cmms_iot_sensors WHERE asset_id=$1`, foreignAssetID))
}

// qmaOutboxRegistrar captures the handlers RegisterOutboxHandlers registers,
// so a test can call one directly without claiming the shared outbox table.
type qmaOutboxRegistrar map[string][]outbox.Handler

func (r qmaOutboxRegistrar) Register(eventType string, handler outbox.Handler) {
	r[eventType] = append(r[eventType], handler)
}

// TestQMACMMSCreateRefusesForeignReferences creates work orders, assets,
// locations and PM schedules that point at rows of another company, and
// raises a calibration event for a foreign asset: each is refused and writes
// nothing.
func TestQMACMMSCreateRefusesForeignReferences(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	foreignCompanyID, foreignAssetID := h.foreignCompany()
	var foreignLocationID, foreignTemplateID, ownLocationID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO locations(company_id,code,name) VALUES($1,$2,'QMA foreign site') RETURNING id`, foreignCompanyID, "QMA-LOC-O-"+f.Suffix).Scan(&foreignLocationID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO task_templates(company_id,name) VALUES($1,'QMA foreign template') RETURNING id`, foreignCompanyID).Scan(&foreignTemplateID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO locations(company_id,code,name) VALUES($1,$2,'QMA own site') RETURNING id`, f.CompanyID, "QMA-LOC-"+f.Suffix).Scan(&ownLocationID))

	// Work orders: a foreign asset or location is refused with a danger flash.
	for name, field := range map[string]url.Values{
		"asset":    {"asset_id": {strconv.FormatInt(foreignAssetID, 10)}},
		"location": {"asset_id": {strconv.FormatInt(f.AssetID, 10)}, "location_id": {strconv.FormatInt(foreignLocationID, 10)}},
	} {
		title := "QMA foreign " + name + " " + f.Suffix
		form := url.Values{"title": {title}, "priority": {"MEDIUM"}, "category": {"CORRECTIVE"}}
		for k, v := range field {
			form[k] = v
		}
		h.requireFlash(h.post("/cmms/work-orders", "/cmms/work-orders/new", form), "danger")
		require.Zero(t, h.count(`SELECT COUNT(*) FROM work_orders WHERE title=$1`, title), "work order with foreign %s", name)
	}
	// Our own asset and location still work.
	ownTitle := "QMA own refs " + f.Suffix
	h.requireFlash(h.post("/cmms/work-orders", "/cmms/work-orders/new", url.Values{
		"title": {ownTitle}, "priority": {"MEDIUM"}, "category": {"CORRECTIVE"},
		"asset_id": {strconv.FormatInt(f.AssetID, 10)}, "location_id": {strconv.FormatInt(ownLocationID, 10)},
	}), "success")
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE title=$1 AND company_id=$2`, ownTitle, f.CompanyID))

	// Assets: a foreign location or parent is refused.
	for name, field := range map[string]url.Values{
		"location": {"location_id": {strconv.FormatInt(foreignLocationID, 10)}},
		"parent":   {"parent_id": {strconv.FormatInt(foreignAssetID, 10)}},
	} {
		code := "QMA-AST-" + name + "-" + f.Suffix
		form := url.Values{"code": {code}, "name": {"QMA asset " + name}, "asset_type": {"EQUIPMENT"}, "criticality": {"MEDIUM"}}
		for k, v := range field {
			form[k] = v
		}
		h.requireFlash(h.post("/cmms/assets", "/cmms/assets/new", form), "danger")
		require.Zero(t, h.count(`SELECT COUNT(*) FROM assets WHERE code=$1`, code), "asset with foreign %s", name)
	}

	// Locations: a foreign parent is refused.
	_, err := h.svc.CreateLocation(ctx, cmms.CreateLocationRequest{CompanyID: f.CompanyID, Code: "QMA-LOC-P-" + f.Suffix, Name: "QMA child site", ParentID: &foreignLocationID, ActorID: f.AdminID})
	require.ErrorIs(t, err, cmms.ErrLocationNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM locations WHERE code=$1`, "QMA-LOC-P-"+f.Suffix))

	// PM schedules: a foreign asset or task template is refused.
	_, err = h.svc.CreatePMSchedule(ctx, cmms.CreatePMScheduleRequest{CompanyID: f.CompanyID, AssetID: foreignAssetID, Name: "QMA foreign asset PM", FrequencyType: "DAILY", FrequencyValue: 1, Active: true, ActorID: f.AdminID})
	require.ErrorIs(t, err, cmms.ErrAssetNotFound)
	_, err = h.svc.CreatePMSchedule(ctx, cmms.CreatePMScheduleRequest{CompanyID: f.CompanyID, AssetID: f.AssetID, Name: "QMA foreign template PM", FrequencyType: "DAILY", FrequencyValue: 1, TaskTemplateID: &foreignTemplateID, Active: true, ActorID: f.AdminID})
	require.ErrorIs(t, err, cmms.ErrTaskTemplateNotFound)
	require.Zero(t, h.count(`SELECT COUNT(*) FROM pm_schedules WHERE name IN ('QMA foreign asset PM','QMA foreign template PM') AND company_id=$1`, f.CompanyID))

	// Calibration events: a foreign asset is acknowledged without a work
	// order, our own asset gets one.
	reg := qmaOutboxRegistrar{}
	cmms.RegisterOutboxHandlers(reg, h.svc, slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil)))
	require.Len(t, reg["qms.calibration.required"], 1)
	calibrate := reg["qms.calibration.required"][0]
	event := func(assetID, findingID int64) outbox.Event {
		payload, err := json.Marshal(cmms.CalibrationRequestedPayload{FindingID: findingID, AssetID: assetID, ActorID: f.AdminID})
		require.NoError(t, err)
		return outbox.Event{ID: findingID, CompanyID: f.CompanyID, EventType: "qms.calibration.required", Payload: payload}
	}
	foreignFinding := time.Now().UnixNano()
	require.NoError(t, calibrate(ctx, event(foreignAssetID, foreignFinding)))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM work_orders WHERE category='CALIBRATION' AND description LIKE $1`, fmt.Sprintf("%%Finding %d", foreignFinding)))
	require.Zero(t, h.count(`SELECT COUNT(*) FROM work_orders WHERE asset_id=$1 AND company_id=$2`, foreignAssetID, f.CompanyID))
	ownFinding := foreignFinding + 1
	require.NoError(t, calibrate(ctx, event(f.AssetID, ownFinding)))
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM work_orders WHERE category='CALIBRATION' AND company_id=$1 AND asset_id=$2 AND description LIKE $3`, f.CompanyID, f.AssetID, fmt.Sprintf("%%Finding %d", ownFinding)))
}

// TestQMACMMSSchemaRefusesForeignReferences writes rows that point at another
// company's asset, location or template straight into the tables: the
// composite company foreign keys of migration 000138 refuse each one.
func TestQMACMMSSchemaRefusesForeignReferences(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newRC11CMMSHarness(t, p, f)
	ctx := context.Background()

	foreignCompanyID, foreignAssetID := h.foreignCompany()
	var foreignLocationID, foreignTemplateID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO locations(company_id,code,name) VALUES($1,$2,'QMA schema foreign site') RETURNING id`, foreignCompanyID, "QMA-SLOC-O-"+f.Suffix).Scan(&foreignLocationID))
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO task_templates(company_id,name) VALUES($1,'QMA schema foreign template') RETURNING id`, foreignCompanyID).Scan(&foreignTemplateID))

	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{"work order asset", `INSERT INTO work_orders(company_id,number,title,asset_id,requester_id,created_by) VALUES($1,$2,'QMA schema',$3,$4,$4)`,
			[]any{f.CompanyID, "WO-QMA-SA-" + f.Suffix, foreignAssetID, f.AdminID}},
		{"work order location", `INSERT INTO work_orders(company_id,number,title,location_id,requester_id,created_by) VALUES($1,$2,'QMA schema',$3,$4,$4)`,
			[]any{f.CompanyID, "WO-QMA-SL-" + f.Suffix, foreignLocationID, f.AdminID}},
		{"asset location", `INSERT INTO assets(company_id,code,name,location_id) VALUES($1,$2,'QMA schema',$3)`,
			[]any{f.CompanyID, "QMA-SA-L-" + f.Suffix, foreignLocationID}},
		{"asset parent", `INSERT INTO assets(company_id,code,name,parent_id) VALUES($1,$2,'QMA schema',$3)`,
			[]any{f.CompanyID, "QMA-SA-P-" + f.Suffix, foreignAssetID}},
		{"location parent", `INSERT INTO locations(company_id,code,name,parent_id) VALUES($1,$2,'QMA schema',$3)`,
			[]any{f.CompanyID, "QMA-SL-P-" + f.Suffix, foreignLocationID}},
		{"pm schedule asset", `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value) VALUES($1,$2,'QMA schema','DAILY',1)`,
			[]any{f.CompanyID, foreignAssetID}},
		{"pm schedule template", `INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,task_template_id) VALUES($1,$2,'QMA schema','DAILY',1,$3)`,
			[]any{f.CompanyID, f.AssetID, foreignTemplateID}},
		{"iot sensor asset", `INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) VALUES($1,$2,$3,'TEMP')`,
			[]any{f.CompanyID, foreignAssetID, "QMA-SS-" + f.Suffix}},
		{"predictive alert asset", `INSERT INTO cmms_predictive_alerts(company_id,asset_id,severity,description) VALUES($1,$2,'HIGH','QMA schema')`,
			[]any{f.CompanyID, foreignAssetID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Exec(ctx, tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, "foreign %s was accepted", tc.name)
			require.Equal(t, "23503", pgErr.Code, pgErr.Message)
		})
	}
}

// TestQMACMMSCompositeKeysMatchOnDelete checks that each composite company
// foreign key of migration 000138 has the same ON DELETE action as the
// single-column key on the same reference, and that deleting an asset with an
// IoT sensor and a predictive alert cascades to both (with NO ACTION on the
// composite keys the delete could fail with 23503, depending on trigger
// firing order).
func TestQMACMMSCompositeKeysMatchOnDelete(t *testing.T) {
	p, f := newRC11Fixture(t)
	ctx := context.Background()

	rows, err := p.Query(ctx, `
		SELECT c.conname, c.confdeltype::text, s.conname, s.confdeltype::text
		FROM pg_constraint c
		JOIN pg_constraint s
		  ON s.conrelid = c.conrelid AND s.confrelid = c.confrelid AND s.contype = 'f'
		 AND array_length(s.conkey, 1) = 1 AND s.conkey[1] = c.conkey[2]
		WHERE c.contype = 'f' AND c.conname LIKE 'fk\_%\_company\_%'
		  AND c.conrelid::regclass::text IN ('work_orders','assets','locations','pm_schedules','cmms_iot_sensors','cmms_predictive_alerts')`)
	require.NoError(t, err)
	type pair struct{ comp, compDel, single, singleDel string }
	var pairs []pair
	for rows.Next() {
		var x pair
		if err := rows.Scan(&x.comp, &x.compDel, &x.single, &x.singleDel); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		pairs = append(pairs, x)
	}
	rows.Close()
	require.NoError(t, rows.Err())
	require.Len(t, pairs, 9, "composite keys of 000138 paired with their single-column keys")
	for _, x := range pairs {
		require.Equal(t, x.singleDel, x.compDel, "%s ON DELETE differs from %s", x.comp, x.single)
	}

	var assetID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO assets(company_id,code,name) VALUES($1,$2,'QMA cascade asset') RETURNING id`,
		f.CompanyID, "QMA-CASC-"+f.Suffix).Scan(&assetID))
	_, err = p.Exec(ctx, `INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type) VALUES($1,$2,$3,'TEMP')`,
		f.CompanyID, assetID, "QMA-CASC-S-"+f.Suffix)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO cmms_predictive_alerts(company_id,asset_id,severity,description) VALUES($1,$2,'HIGH','QMA cascade alert')`,
		f.CompanyID, assetID)
	require.NoError(t, err)

	_, err = p.Exec(ctx, `DELETE FROM assets WHERE id=$1`, assetID)
	require.NoError(t, err, "deleting an asset with a sensor and an alert")
	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM cmms_iot_sensors WHERE asset_id=$1) + (SELECT COUNT(*) FROM cmms_predictive_alerts WHERE asset_id=$1)`, assetID).Scan(&n))
	require.Zero(t, n, "sensor and alert rows survived the asset delete")
}
