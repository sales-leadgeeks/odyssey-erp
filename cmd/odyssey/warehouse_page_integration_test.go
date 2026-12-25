//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAWaveIsPickedOnThePage follows delivery orders and a single product through the page of the warehouse.
func TestAWaveIsPickedOnThePage(t *testing.T) {
	f := newStockSuite(t)
	keeper := f.user("wave", f.company, "wms.manage")
	f.user("watch", f.company, "wms.view")
	other, _, _ := f.httpSuite.company("Z")
	f.user("stranger", other, "wms.manage")
	c, viewer, stranger := f.signIn("wave"), f.signIn("watch"), f.signIn("stranger")
	f.stock(f.a, 10, 100)
	const page = "/wms/operations"
	look := func(c *sweepClient) string {
		w := c.do(http.MethodGet, page, nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	tell := func(path string, form url.Values, want string) {
		t.Helper()
		_, said := c.tell(path, form)
		require.Contains(t, said, want)
	}
	customer := f.id(`INSERT INTO customers(company_id,code,name,created_by) VALUES($1,$2,'Toko Maju',$3) RETURNING id`, f.company, "C"+f.suffix, keeper)
	delivery := func(number string, warehouse int64, qty float64) int64 {
		order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,CURRENT_DATE,'CONFIRMED',$4) RETURNING id`, "SO"+number+f.suffix, f.company, customer, keeper)
		line := f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order) VALUES($1,$2,$3,'PCS',1,1,1) RETURNING id`, order, f.a, qty)
		id := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,$6) RETURNING id`, number+f.suffix, f.company, order, warehouse, customer, keeper)
		f.exec(`INSERT INTO delivery_order_lines(delivery_order_id,sales_order_line_id,product_id,quantity_to_deliver,uom,unit_price) VALUES($1,$2,$3,$4,'PCS',1)`, id, line, f.a, qty)
		return id
	}
	mine, elsewhere := delivery("DO1-", f.warehouse, 4), delivery("DO2-", f.httpSuite.warehouse(f.company, "Q"), 1)
	id := func(n int64) string { return fmt.Sprint(n) }

	require.NotContains(t, look(viewer), "New wave", "somebody who may only look")
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, "/wms/waves", url.Values{"warehouse_id": {id(f.warehouse)}}, nil).Code)
	tell("/wms/waves", url.Values{"warehouse_id": {id(f.warehouse)}}, "The wave was created")
	wave := f.id(`SELECT id FROM wms_pick_waves WHERE company_id=$1`, f.company)
	at := fmt.Sprintf("/wms/waves/%d", wave)
	require.Equal(t, fmt.Sprint("W-", wave), f.text(`SELECT number FROM wms_pick_waves WHERE id=$1`, wave))
	require.Contains(t, look(c), "DO1-"+f.suffix)
	require.NotContains(t, look(c), "DO2-"+f.suffix, "of another warehouse")
	require.NotContains(t, look(stranger), "W-"+id(wave))
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, at+"/release", nil, nil).Code)

	add := url.Values{"wave_id": {id(wave)}, "delivery_order_id": {id(mine)}}
	tell("/wms/pick-tasks", add, "The tasks were added")
	tell("/wms/pick-tasks", add, "another wave has it")
	tell("/wms/pick-tasks", url.Values{"wave_id": {id(wave)}, "delivery_order_id": {id(elsewhere)}}, "of another warehouse")
	tell("/wms/pick-tasks", url.Values{"wave_id": {id(wave)}, "sku": {"nothing"}, "requested_qty": {"1"}}, "is not known")
	tell("/wms/pick-tasks", url.Values{"wave_id": {id(wave)}, "sku": {f.text(`SELECT LOWER(sku) FROM products WHERE id=$1`, f.a)}, "requested_qty": {"2"}}, "The tasks were added")
	ordered, loose := f.id(`SELECT id FROM wms_pick_tasks WHERE delivery_order_id=$1`, mine), f.id(`SELECT id FROM wms_pick_tasks WHERE wave_id=$1 AND delivery_order_id IS NULL`, wave)
	task := func(id int64, step string) string { return fmt.Sprintf("/wms/pick-tasks/%d/%s", id, step) }
	n := 0
	scan := func(qty string) url.Values {
		n++
		return url.Values{"barcode": {"899"}, "quantity": {qty}, "idempotency_key": {fmt.Sprint(n)}}
	}
	status := func(id int64) string {
		return f.text(`SELECT status||' '||TRIM_SCALE(picked_qty) FROM wms_pick_tasks WHERE id=$1`, id)
	}

	tell(task(ordered, "scan"), scan("1"), "not released yet")
	tell(at+"/release", nil, "The wave was released")
	require.Equal(t, keeper, f.id(`SELECT released_by FROM wms_pick_waves WHERE id=$1`, wave))
	tell(task(ordered, "scan"), scan("1"), "is not known")
	tell("/wms/barcodes", url.Values{"barcode": {"899"}, "sku": {f.text(`SELECT sku FROM products WHERE id=$1`, f.a)}}, "The barcode was saved")
	tell(task(ordered, "scan"), scan("5"), "not more than is asked for")
	key := regexp.MustCompile(`name="idempotency_key" value="([0-9a-f-]{36})"`).FindStringSubmatch(look(c))
	require.NotNil(t, key, "a form counts once")
	once := scan("1")
	once.Set("idempotency_key", key[1])
	tell(task(ordered, "scan"), once, "Counted")
	tell(task(ordered, "scan"), once, "Counted")
	require.Equal(t, "PICKING 1", status(ordered))

	// Three scanners at once: none of their counts is lost.
	var wg sync.WaitGroup
	for range 3 {
		client, form := f.signIn("wave"), scan("1")
		wg.Go(func() { client.do(http.MethodPost, task(ordered, "scan"), form, nil) })
	}
	wg.Wait()
	c = f.signIn("wave")
	require.Equal(t, "PICKED 4", status(ordered))

	tell(at+"/complete", nil, "all tasks have to be packed")
	tell(task(ordered, "ship"), nil, "does not fit the present state")
	tell(task(ordered, "pack"), nil, "Saved")
	require.Contains(t, look(c), "Confirm the delivery order first")
	tell(task(ordered, "ship"), nil, "Confirm the delivery order first")
	require.Equal(t, "PACKED 4", status(ordered))
	f.exec(`UPDATE delivery_orders SET status='CONFIRMED',confirmed_at=NOW() WHERE id=$1`, mine)
	tell(task(ordered, "ship"), nil, "Shipped")
	require.Equal(t, "10@100", f.have(f.a), "the delivery order has taken them out of stock")

	// Of the loose product only one is found.
	tell(task(loose, "scan"), scan("1"), "Counted")
	tell(task(loose, "pack"), url.Values{"short": {"true"}}, "Saved")
	tell(task(loose, "ship"), nil, "Shipped")
	require.Equal(t, "9@100", f.have(f.a))
	tell(at+"/complete", nil, "The wave is complete")
	require.NotContains(t, look(c), "W-"+id(wave))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='wms.wave.complete' AND entity_id=$1 AND actor_id=$2 AND company_id=$3`, id(wave), keeper, f.company))

	// Bins, put-away and machines.
	tell("/wms/bins", url.Values{"warehouse_id": {id(f.warehouse)}, "code": {"R1"}, "name": {"Rak 1"}, "capacity": {"12.5"}}, "The bin was created")
	tell("/wms/bins", url.Values{"warehouse_id": {id(f.warehouse)}, "code": {"R1"}, "name": {"Rak 1"}}, "There is one of that name already")
	bin := f.id(`SELECT id FROM wms_bins WHERE company_id=$1`, f.company)
	tell("/wms/putaway", url.Values{"bin_id": {id(bin)}, "sku": {"899"}, "quantity": {"3"}}, "The put-away was created")
	away := f.id(`SELECT id FROM wms_putaway_tasks WHERE company_id=$1`, f.company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/wms/putaway/%d/complete", away), nil, nil).Code)
	tell(fmt.Sprintf("/wms/putaway/%d/complete", away), nil, "The goods were put away")
	tell(fmt.Sprintf("/wms/putaway/%d/complete", away), nil, "does not fit the present state")
	tell("/wms/mhe", url.Values{"name": {"Forklift 3"}, "type": {"forklift"}}, "The machine was added")
	machine := f.id(`SELECT id FROM wms_mhe_equipment WHERE company_id=$1`, f.company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/wms/mhe/%d/status", machine), url.Values{"status": {"OFFLINE"}}, nil).Code)
	tell(fmt.Sprintf("/wms/mhe/%d/status", machine), url.Values{"status": {"MAINTENANCE"}}, "state of the machine was saved")
	require.Contains(t, look(c), "Forklift 3")

	// A wave that is cancelled lets its delivery orders go.
	tell("/wms/waves", url.Values{"warehouse_id": {id(f.warehouse)}, "number": {"Sore"}}, "The wave was created")
	second, late := f.id(`SELECT id FROM wms_pick_waves WHERE company_id=$1 AND number='Sore'`, f.company), delivery("DO3-", f.warehouse, 1)
	tell("/wms/pick-tasks", url.Values{"wave_id": {id(second)}, "delivery_order_id": {id(late)}}, "The tasks were added")
	tell(fmt.Sprintf("/wms/waves/%d/cancel", second), nil, "The wave was cancelled")
	require.Equal(t, "CANCELLED", f.text(`SELECT status FROM wms_pick_tasks WHERE delivery_order_id=$1`, late))
}

// TestStartPagesShowTheirCompany: the start pages of maintenance, quality and production count what is there, and
// nothing of another company.
func TestStartPagesShowTheirCompany(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		startPages(t, "full", map[string]string{"/cmms/dashboard": "WO-77 · Ganti oli / filter", "/qms/dashboard": "NCR-88 · Retak", "/mrp/quality": "NCR-88 · Retak"})
	})
	t.Run("v0.10-core", func(t *testing.T) {
		startPages(t, "v0.10-core", map[string]string{"/cmms/dashboard": "WO-77 · Ganti oli / filter", "/mrp/quality": "NCR-88 · Retak"})
	})
}

func startPages(t *testing.T, profile string, pages map[string]string) {
	f := newHTTPSuiteFor(t, profile)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	user := f.user("lead", company, "cmms.work_order.view", "qms.ncr.view", "mrp.manage")
	f.user("stranger", other, "cmms.work_order.view", "qms.ncr.view", "mrp.manage")
	f.exec(`INSERT INTO work_orders(company_id,number,title,status,priority,planned_end,requester_id,created_by) VALUES($1,'WO-77','Ganti oli / filter','PLANNED','HIGH',NOW()-INTERVAL '2 days',$2,$2)`, company, user)
	f.exec(`INSERT INTO ncrs(company_id,number,title,description,source_type,category,severity,status,detected_by,created_by) VALUES($1,'NCR-88','Retak','x','PRODUCTION','PRODUCT','CRITICAL','OPEN',$2,$2)`, company, user)
	lead, stranger := f.signIn("lead"), f.signIn("stranger")
	for path, want := range pages {
		w := lead.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		require.Contains(t, w.Body.String(), want, path)
		require.Contains(t, w.Body.String(), "Needs attention", path)
		w = stranger.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		require.NotContains(t, w.Body.String(), want, path)
	}
}
