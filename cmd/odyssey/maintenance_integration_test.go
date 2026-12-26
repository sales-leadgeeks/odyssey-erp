//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMaintenanceFromThePages: what the services of maintenance could do and no page offered.
func TestMaintenanceFromThePages(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	all := []string{"cmms.asset.view", "cmms.asset.manage", "cmms.work_order.view", "cmms.work_order.execute", "cmms.request.create", "cmms.plan.view", "cmms.plan.manage"}
	user := f.user("mechanic", company, all...)
	f.user("viewer", company, "cmms.asset.view", "cmms.work_order.view")
	f.user("stranger", other, all...)
	c, viewer, stranger := f.signIn("mechanic"), f.signIn("viewer"), f.signIn("stranger")
	tell := func(path string, form url.Values, want string) {
		t.Helper()
		_, said := c.tell(path, form)
		require.Contains(t, said, want)
	}
	page := func(c *sweepClient, path string) string {
		t.Helper()
		w := c.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		return w.Body.String()
	}
	at := func(format string, id int64) string { return fmt.Sprintf(format, id) }

	tell("/cmms/locations", url.Values{"code": {"GD"}, "name": {"Gudang / utama"}}, "The location was saved")
	hall := f.id(`SELECT id FROM locations WHERE company_id=$1`, company)
	tell("/cmms/locations", url.Values{"code": {"GD-1"}, "name": {"Lantai 1"}, "within_location_id": {fmt.Sprint(hall)}}, "The location was saved")
	require.Contains(t, page(c, "/cmms/locations"), "GD · Gudang / utama</td>")
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, "/cmms/locations", url.Values{"code": {"X"}, "name": {"X"}}, nil).Code)
	require.Equal(t, http.StatusBadRequest, stranger.do(http.MethodPost, "/cmms/locations", url.Values{"code": {"X"}, "name": {"X"}, "within_location_id": {fmt.Sprint(hall)}}, nil).Code)
	require.Contains(t, page(c, "/cmms/assets/new"), "GD-1 · Lantai 1")
	tell("/cmms/assets", url.Values{"code": {"KMP"}, "name": {"Kompresor"}, "asset_type": {"EQUIPMENT"}, "criticality": {"A"}, "location_id": {fmt.Sprint(hall)}}, "Asset created")
	asset := f.id(`SELECT id FROM assets WHERE company_id=$1 AND location_id=$2`, company, hall)

	// A schedule by hours of operation, with its steps.
	tell(at("/cmms/assets/%d/meter-readings", asset), url.Values{"reading_type": {"HOURS"}, "value": {"100"}}, "recorded")
	tell("/cmms/pm-schedules", url.Values{"asset_id": {fmt.Sprint(asset)}, "name": {"Ganti oli"}, "frequency_type": {"METER_BASED"}, "frequency_value": {"250"}, "meter_reading_type": {"HOURS"}, "active": {"true"}, "steps": {"Matikan mesin\r\n\r\nBuang oli lama\r\n"}}, "created")
	schedule := f.id(`SELECT id FROM pm_schedules WHERE company_id=$1`, company)
	require.Contains(t, page(c, at("/cmms/pm-schedules/%d", schedule)), "350 HOURS")
	tell("/cmms/pm-schedules/run-due", nil, "Generated 0")
	tell(at("/cmms/assets/%d/meter-readings", asset), url.Values{"reading_type": {"HOURS"}, "value": {"360"}}, "recorded")
	tell("/cmms/pm-schedules/run-due", nil, "Generated 1")
	order := f.id(`SELECT id FROM work_orders WHERE company_id=$1`, company)
	orders := at("/cmms/work-orders/%d", order)
	require.Equal(t, "Matikan mesin,Buang oli lama", f.text(`SELECT STRING_AGG(title,',' ORDER BY sequence) FROM work_order_tasks WHERE work_order_id=$1`, order))
	first := f.id(`SELECT MIN(id) FROM work_order_tasks WHERE work_order_id=$1`, order)
	require.NotContains(t, page(viewer, orders), orders+"/tasks")
	tell(orders+"/tasks", url.Values{"title": {" "}}, "Write what is to be done")
	tell(orders+"/tasks", url.Values{"title": {"Catat jam operasi"}}, "The step was added")
	tell(fmt.Sprintf("%s/tasks/%d", orders, first), url.Values{"done": {"true"}}, "Saved")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM work_order_tasks WHERE work_order_id=$1 AND completed_at IS NOT NULL AND assignee_id=$2`, order, user))
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("%s/tasks/%d", orders, first), url.Values{"done": {"false"}}, nil).Code)
	f.exec(`UPDATE work_orders SET status='CANCELLED' WHERE id=$1`, order)
	tell(orders+"/tasks", url.Values{"title": {"Terlambat"}}, "completed, closed or cancelled")

	// Dates of a work order are asked for, and make it late.
	require.Contains(t, page(c, "/cmms/work-orders/new"), `name="planned_end"`)
	late := url.Values{"title": {"Las rangka"}, "priority": {"HIGH"}, "category": {"CORRECTIVE"}, "planned_end": {"soon"}}
	tell("/cmms/work-orders", late, "Enter a proper date")
	late.Set("planned_end", "2026-01-05")
	tell("/cmms/work-orders", late, "created")
	require.Equal(t, "2026-01-05", f.text(`SELECT (planned_end AT TIME ZONE 'Asia/Jakarta')::date::text FROM work_orders WHERE company_id=$1 AND title='Las rangka'`, company))

	// Sensors, and what they warn about.
	tell("/cmms/sensors", url.Values{"code": {"T-1"}, "kind": {"suhu"}, "asset_id": {fmt.Sprint(asset)}}, "The sensor was registered")
	sensor := f.id(`SELECT id FROM cmms_iot_sensors WHERE company_id=$1`, company)
	read := func() int {
		return c.sendJSON(http.MethodPost, "/cmms/iot/readings", fmt.Sprintf(`{"SensorID":%d,"Value":71.5}`, sensor)).Code
	}
	require.Equal(t, http.StatusCreated, read())
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_iot_reading' AND company_id=$1 AND actor_id=$2`, company, user), "somebody entered it")
	require.Contains(t, page(viewer, "/cmms/sensors"), "71,5")
	require.NotContains(t, page(stranger, "/cmms/sensors"), "T-1")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, at("/cmms/sensors/%d/status", sensor), url.Values{"active": {"false"}}, nil).Code)
	tell(at("/cmms/sensors/%d/status", sensor), url.Values{"active": {"false"}}, "Saved")
	require.NotEqual(t, http.StatusCreated, read(), "out of use")
	model := f.id(`INSERT INTO cmms_predictive_models(company_id,asset_type,model_name,version,accuracy) VALUES($1,'EQUIPMENT','m','1',0.9) RETURNING id`, company)
	alert := f.id(`INSERT INTO cmms_predictive_alerts(company_id,asset_id,sensor_id,model_id,severity,description) VALUES($1,$2,$3,$4,'CRITICAL','Suhu 95') RETURNING id`, company, asset, sensor, model)
	resolve := at("/cmms/sensors/alerts/%d/resolve", alert)
	require.Contains(t, page(viewer, "/cmms/sensors"), "Suhu 95")
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, resolve, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, resolve, nil, nil).Code)
	tell(resolve, url.Values{"work_order": {"true"}}, "The work order was made")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM work_orders WHERE company_id=$1 AND asset_id=$2 AND description='Suhu 95' AND priority='HIGH'`, company, asset))
	tell(resolve, url.Values{"work_order": {"true"}}, "has been dealt with")

	// A new spare part leads to the list, which shows its stock.
	warehouse, product := f.warehouse(company, "W"), f.product(company, "SEAL")
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,3,10)`, warehouse, product)
	w := c.do(http.MethodPost, "/cmms/spare-parts", url.Values{"code": {"SL"}, "name": {"Seal"}, "unit_of_measure": {"PCS"}, "reorder_point": {"5"}, "product_id": {fmt.Sprint(product)}, "warehouse_id": {fmt.Sprint(warehouse)}}, nil)
	require.Equal(t, fmt.Sprintf("/cmms/spare-parts#part-%d", f.id(`SELECT id FROM spare_parts WHERE company_id=$1`, company)), w.Header().Get("Location"))
	html := page(c, "/cmms/spare-parts")
	require.Contains(t, html, "3 PCS")
	require.Contains(t, html, "Pesan / Order")
}
