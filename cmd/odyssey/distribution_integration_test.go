//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestNobodyApprovesTheirOwnTransfer, whatever rights they hold, and each step of a
// transfer happens once.
func TestNobodyApprovesTheirOwnTransfer(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	from, to, product := f.warehouse(company, "F"), f.warehouse(company, "T"), f.product(company, "P")
	creator, c := f.everything("creator", company)
	approver, second := f.everything("approver", company)
	_, away := f.everything("away", other)
	w := c.sendJSON(http.MethodPost, "/distribution/transfers", fmt.Sprintf(`{"from_warehouse_id":%d,"to_warehouse_id":%d}`, from, to))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	transfer := f.id(`SELECT MAX(id) FROM transfer_orders WHERE company_id=$1`, company)
	lineBy := func(c *sweepClient) int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/lines", transfer), fmt.Sprintf(`{"product_id":%d,"quantity":"3"}`, product)).Code
	}
	line := func() int { return lineBy(c) }
	require.Equal(t, http.StatusForbidden, lineBy(second), "whoever approves does not add")
	require.Less(t, line(), 300)
	step := func(c *sweepClient, name, body string) int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/%s", transfer, name), body).Code
	}
	status := func() string { return f.text(`SELECT status FROM transfer_orders WHERE id=$1`, transfer) }
	require.Equal(t, http.StatusForbidden, step(c, "approve", ""))
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, step(away, "approve", ""))
	require.Equal(t, "DRAFT", status())
	require.Equal(t, http.StatusOK, step(second, "approve", ""))
	require.Equal(t, fmt.Sprintf("APPROVED %d %d", creator, approver), f.text(`SELECT status||' '||created_by||' '||approved_by FROM transfer_orders WHERE id=$1 AND approved_at IS NOT NULL`, transfer))
	require.GreaterOrEqual(t, step(second, "approve", ""), 400, "once")
	require.GreaterOrEqual(t, line(), 400, "what was approved does not change")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='distribution.transfer_approved' AND entity_id=$1::text AND actor_id=$2`, fmt.Sprint(transfer), approver))
	var refusal map[string]any
	require.NoError(t, json.Unmarshal(c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/approve", transfer), "").Body.Bytes(), &refusal))
}

// TestARefusedDispatchChangesNothing: of two dispatches at once, the transport and the
// status are those of the same one.
func TestARefusedDispatchChangesNothing(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	from, to := f.warehouse(company, "F"), f.warehouse(company, "T")
	creator, _ := f.everything("creator", company)
	approver, c := f.everything("approver", company)
	carriers := [2]int64{}
	for i := range carriers {
		carriers[i] = f.id(`INSERT INTO carriers(company_id,carrier_code,carrier_name,created_by,updated_by) VALUES($1,$2,'C',$3,$3) RETURNING id`, company, fmt.Sprint("C", i, f.suffix), creator)
	}
	for i := range 20 {
		transfer := f.id(`INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,status,created_by,approved_by,approved_at) VALUES($1,$2,$3,$4,'APPROVED',$5,$6,NOW()) RETURNING id`, company, fmt.Sprint("T", i, f.suffix), from, to, creator, approver)
		var codes [2]int
		var wg sync.WaitGroup
		for k := range carriers {
			wg.Go(func() {
				codes[k] = c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/dispatch", transfer), fmt.Sprintf(`{"carrier_id":%d}`, carriers[k])).Code
			})
		}
		wg.Wait()
		winner := 0
		if codes[1] == http.StatusOK {
			winner = 1
		}
		require.Equal(t, http.StatusOK, codes[winner])
		require.GreaterOrEqual(t, codes[1-winner], 400)
		require.Equal(t, fmt.Sprint("IN_TRANSIT ", carriers[winner]), f.text(`SELECT status||' '||carrier_id FROM transfer_orders WHERE id=$1`, transfer))
	}
}

// TestALoadMovesAsAWhole: dispatching and delivering change the load, its shipments,
// the stock and the ledger together, or nothing.
func TestALoadMovesAsAWhole(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	from, product, second := f.warehouse(company, "F"), f.product(company, "P"), f.product(company, "Q")
	user, c := f.everything("planner", company)
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,5),($1,$3,1,5)`, from, product, second)
	carrier := f.id(`INSERT INTO carriers(company_id,carrier_code,carrier_name,created_by,updated_by) VALUES($1,$2,'C',$3,$3) RETURNING id`, company, "C"+f.suffix, user)
	post := func(path, body string) (int, string) {
		w := c.sendJSON(http.MethodPost, path, body)
		return w.Code, w.Body.String()
	}
	ready := func(quantities ...string) int64 {
		code, body := post("/distribution/loads", fmt.Sprintf(`{"origin_warehouse_id":%d,"destination_city":"Bandung","destination_country":"ID"}`, from))
		require.Equal(t, http.StatusCreated, code, body)
		load := f.id(`SELECT MAX(id) FROM loads WHERE company_id=$1`, company)
		for i, quantity := range quantities {
			code, body = post(fmt.Sprintf("/distribution/loads/%d/shipments", load), fmt.Sprintf(`{"shipment_type":"DELIVERY","lines":[{"product_id":%d,"quantity":%s}]}`, []int64{product, second}[i], quantity))
			require.Equal(t, http.StatusCreated, code, body)
		}
		code, body = post(fmt.Sprintf("/distribution/loads/%d/ready", load), "")
		require.Equal(t, http.StatusOK, code, body)
		return load
	}
	state := func(load int64) string {
		return f.text(`SELECT l.status||' '||COALESCE(l.carrier_id::text,'-')||' '||(SELECT STRING_AGG(DISTINCT s.status,',' ORDER BY s.status) FROM shipments s JOIN load_items i ON i.shipment_id=s.id WHERE i.load_id=l.id) FROM loads l WHERE l.id=$1`, load)
	}
	stock := func() string {
		return f.text(`SELECT STRING_AGG(TRIM_SCALE(qty)::text,' ' ORDER BY product_id) FROM inventory_balances WHERE warehouse_id=$1`, from)
	}
	step := func(load int64, name, body string) (int, string) {
		return post(fmt.Sprintf("/distribution/loads/%d/%s", load, name), body)
	}
	with := func(service string) string {
		return fmt.Sprintf(`{"carrier_id":%d,"carrier_service_type":"%s"}`, carrier, service)
	}

	// A mistake, corrected, does not leave the load behind.
	load := ready("4", "1")
	before := state(load)
	code, body := step(load, "dispatch", with("EXPRES"))
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "OVERNIGHT")
	require.Equal(t, before, state(load))
	f.exec(`UPDATE shipments SET status='CANCELLED' WHERE id=(SELECT MAX(shipment_id) FROM load_items WHERE load_id=$1)`, load)
	code, body = step(load, "dispatch", with("EXPRESS"))
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "CANCELLED")
	require.Contains(t, state(load), "READY - ")
	f.exec(`UPDATE shipments SET status='DRAFT' WHERE id=(SELECT MAX(shipment_id) FROM load_items WHERE load_id=$1)`, load)
	code, body = step(load, "dispatch", with(" express"))
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, fmt.Sprint("IN_TRANSIT ", carrier, " IN_TRANSIT"), state(load))

	// Nothing joins a load that is about to leave.
	for range 12 {
		racing := ready("1")
		var wg sync.WaitGroup
		wg.Go(func() { step(racing, "dispatch", with("EXPRESS")) })
		wg.Go(func() {
			post(fmt.Sprintf("/distribution/loads/%d/shipments", racing), fmt.Sprintf(`{"shipment_type":"DELIVERY","lines":[{"product_id":%d,"quantity":1}]}`, second))
		})
		wg.Wait()
		require.Equal(t, fmt.Sprint("IN_TRANSIT ", carrier, " IN_TRANSIT"), state(racing))
	}
	unknown := ready("1")
	code, _ = step(unknown, "dispatch", `{"carrier_id":987654321,"carrier_service_type":"EXPRESS"}`)
	require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, code)

	// Goods on hold, and goods that are not there, stop all of it.
	hold := f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,warehouse_id,reason,status,created_by) VALUES($1,'MANUAL',1,$2,$3,'Broken','ACTIVE',$4) RETURNING id`, company, second, from, user)
	code, body = step(load, "deliver", "{}")
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "quality hold")
	require.Equal(t, "10 1", stock())
	require.Contains(t, state(load), "IN_TRANSIT")
	f.exec(`UPDATE qms_holds SET status='RELEASED' WHERE id=$1`, hold)
	f.exec(`UPDATE inventory_balances SET qty=0 WHERE warehouse_id=$1 AND product_id=$2`, from, second)
	code, body = step(load, "deliver", "{}")
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "not enough stock")
	require.Equal(t, "10 0", stock())
	f.exec(`UPDATE inventory_balances SET qty=1 WHERE warehouse_id=$1 AND product_id=$2`, from, second)

	// Delivered by several people at once, the goods leave once.
	var codes [4]int
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = step(load, "deliver", "{}") })
	}
	wg.Wait()
	delivered := 0
	for _, code := range codes {
		if code == http.StatusOK {
			delivered++
		}
	}
	require.Equal(t, 1, delivered, "%v", codes)
	require.Equal(t, "6 0", stock())
	require.Contains(t, state(load), "DELIVERED")
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM inventory_tx WHERE ref_module='DISTRIBUTION' AND warehouse_id=$1`, from))

	// A rule about the vehicle is asked when there is one.
	rule := func(kind string) (int, string) {
		return post("/distribution/planning/rules", fmt.Sprintf(`{"warehouse_id":%d,"rule_name":"Big ones","rule_type":"%s","vehicle_type_required":"truck","custom_rule_expression":"x"}`, from, kind))
	}
	code, _ = rule("CUSTOM")
	require.Equal(t, http.StatusBadRequest, code)
	code, body = rule("VEHICLE_TYPE")
	require.Equal(t, http.StatusCreated, code, body)
	// One with an expression from before blocks loads until it is switched off.
	old := f.id(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,custom_rule_expression,is_active,created_by) VALUES($1,$2,'Old','CUSTOM','x',TRUE,$3) RETURNING id`, company, from, user)
	require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/distribution/planning/rules?warehouse_id=%d", from), nil, nil).Body.String(), "Old")
	require.Contains(t, c.do(http.MethodGet, "/distribution/planning/rules", nil, nil).Body.String(), "Old")
	_, stranger := f.everything("stranger", f.id(`INSERT INTO companies(code,name) VALUES($1,'B') RETURNING id`, "B"+f.suffix))
	require.Equal(t, http.StatusNotFound, stranger.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/planning/rules/%d/active", old), `{"active":false}`).Code)
	require.NotContains(t, stranger.do(http.MethodGet, "/distribution/planning/rules", nil, nil).Body.String(), "Old")
	code, body = post(fmt.Sprintf("/distribution/planning/rules/%d/active", old), `{"active":false}`)
	require.Equal(t, http.StatusOK, code, body)
	code, _ = post("/distribution/planning/rules/987654321/active", `{"active":false}`)
	require.Equal(t, http.StatusNotFound, code)
	heavy := f.id(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,max_items_per_load,is_active,created_by) VALUES($1,$2,'At most none','CAPACITY',0,TRUE,$3) RETURNING id`, company, from, user)
	code, body = post("/distribution/loads", fmt.Sprintf(`{"origin_warehouse_id":%d,"destination_city":"Bandung","destination_country":"ID"}`, from))
	require.Equal(t, http.StatusCreated, code, body)
	full := f.id(`SELECT MAX(id) FROM loads WHERE company_id=$1`, company)
	code, body = post(fmt.Sprintf("/distribution/loads/%d/shipments", full), fmt.Sprintf(`{"shipment_type":"DELIVERY","lines":[{"product_id":%d,"quantity":1}]}`, product))
	require.Equal(t, http.StatusCreated, code, body)
	code, body = step(full, "ready", "")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "At most none")
	// What joins a load after it was made ready counts as well.
	f.exec(`UPDATE planning_rules SET rule_name='At most two',max_items_per_load=2 WHERE id=$1`, heavy)
	grown := ready("1")
	code, body = post(fmt.Sprintf("/distribution/loads/%d/shipments", grown), fmt.Sprintf(`{"shipment_type":"DELIVERY","lines":[{"product_id":%d,"quantity":2}]}`, product))
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "At most two")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM load_items WHERE load_id=$1`, grown))
	// So does a rule that is new since then.
	f.exec(`UPDATE planning_rules SET max_items_per_load=0 WHERE id=$1`, heavy)
	code, body = step(grown, "dispatch", with("EXPRESS"))
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, state(grown), "READY")
	f.exec(`UPDATE planning_rules SET max_items_per_load=2 WHERE id=$1`, heavy)
	code, body = step(grown, "dispatch", with("EXPRESS"))
	require.Equal(t, http.StatusOK, code, body)
	f.exec(`UPDATE planning_rules SET is_active=FALSE WHERE id=$1`, heavy)
	load = ready("1")
	fleet := f.id(`INSERT INTO fleets(company_id,fleet_name,fleet_code,fleet_type,created_by) VALUES($1,'F',$2,'OWN',$3) RETURNING id`, company, "FL"+f.suffix, user)
	van := f.id(`INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,created_by) VALUES($1,$2,$3,$3,'VAN',$4) RETURNING id`, company, fleet, "V"+f.suffix, user)
	driver := f.id(`INSERT INTO drivers(company_id,driver_name,driver_code,license_number,created_by) VALUES($1,'D',$2,$2,$3) RETURNING id`, company, "D"+f.suffix, user)
	own := fmt.Sprintf(`{"vehicle_id":%d,"driver_id":%d}`, van, driver)
	code, body = step(load, "dispatch", own)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "requires a vehicle of type TRUCK")
	f.exec(`UPDATE vehicles SET vehicle_type='TRUCK' WHERE id=$1`, van)
	code, body = step(load, "dispatch", own)
	require.Equal(t, http.StatusOK, code, body)
	code, _ = step(987654321, "dispatch", own)
	require.Equal(t, http.StatusNotFound, code)
}

// TestDistributionStaysInItsCompany: nobody finds or changes a record of another company, neither in the application,
// where recordAccess refuses first, nor in the module without it.
func TestDistributionStaysInItsCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	from, to, product := f.warehouse(company, "F"), f.warehouse(company, "T"), f.product(company, "P")
	owner, home := f.everything("owner", company)
	stranger, away := f.everything("stranger", other)
	carrier := f.id(`INSERT INTO carriers(company_id,carrier_code,carrier_name,created_by,updated_by) VALUES($1,$2,'C',$3,$3) RETURNING id`, company, "C"+f.suffix, owner)

	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	routes := chi.NewRouter()
	app.NewDistributionHandler(f.pool, logistics.NewService(f.pool), stock).MountRoutes(routes, func(...string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return next }
	})
	alone := func(method, path, body string) int {
		session := &shared.Session{}
		session.SetUser(fmt.Sprint(stranger))
		session.Set("company_id", fmt.Sprint(other))
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r.WithContext(shared.ContextWithSession(r.Context(), session)))
		return w.Code
	}

	load := func(status string) int64 {
		return f.id(`INSERT INTO loads(company_id,load_number,origin_warehouse_id,destination_city,status,created_by) VALUES($1,$2,$3,'Bandung',$4,$5) RETURNING id`, company, fmt.Sprint(status, f.id(`SELECT COALESCE(MAX(id),0) FROM loads`), f.suffix), from, status, owner)
	}
	route := func(status string) int64 {
		return f.id(`INSERT INTO delivery_routes(company_id,load_id,route_number,status,created_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, company, load("PLANNED"), status+f.suffix, status, owner)
	}
	transfer := func(status string) int64 {
		id := f.id(`INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,status,created_by,carrier_id) VALUES($1,$2,$3,$4,$5,$6,CASE WHEN $5='IN_TRANSIT' THEN $7::bigint END) RETURNING id`, company, status+f.suffix, from, to, status, owner, carrier)
		f.exec(`INSERT INTO transfer_order_lines(company_id,transfer_order_id,product_id,quantity_requested) VALUES($1,$2,$3,1)`, company, id, product)
		return id
	}
	draft, ready, moving := load("DRAFT"), load("READY"), load("IN_TRANSIT")
	drawn, better := route("DRAFT"), route("OPTIMIZED")
	f.exec(`INSERT INTO route_stops(company_id,route_id,stop_sequence,stop_type,warehouse_id) VALUES($1,$2,1,'WAREHOUSE',$3)`, company, drawn, to)
	written, approved, sent := transfer("DRAFT"), transfer("APPROVED"), transfer("IN_TRANSIT")
	rule := f.id(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,max_items_per_load,is_active,created_by) VALUES($1,$2,'R','CAPACITY',5,TRUE,$3) RETURNING id`, company, from, owner)
	state := func() string {
		return f.text(`SELECT CONCAT_WS(' ',(SELECT STRING_AGG(l::text,' ' ORDER BY id) FROM loads l WHERE company_id=$1),(SELECT STRING_AGG(r::text,' ' ORDER BY id) FROM delivery_routes r WHERE company_id=$1),
			(SELECT STRING_AGG(s::text,' ' ORDER BY id) FROM route_stops s WHERE company_id=$1),(SELECT STRING_AGG(o::text,' ' ORDER BY id) FROM transfer_orders o WHERE company_id=$1),
			(SELECT STRING_AGG(l::text,' ' ORDER BY id) FROM transfer_order_lines l WHERE company_id=$1),(SELECT STRING_AGG(p::text,' ' ORDER BY id) FROM planning_rules p WHERE company_id=$1),
			(SELECT COUNT(*) FROM shipments WHERE company_id IN ($1,$2)),(SELECT COUNT(*) FROM load_items),(SELECT COUNT(*) FROM delivery_routes))`, company, other)
	}
	before := state()
	by := fmt.Sprintf(`{"carrier_id":%d,"carrier_service_type":"EXPRESS"}`, carrier)
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, fmt.Sprintf("/planning/rules/%d/active", rule), `{"active":false}`},
		{http.MethodGet, fmt.Sprintf("/loads/%d", draft), ""},
		{http.MethodGet, fmt.Sprintf("/loads/%d/utilization", draft), ""},
		{http.MethodPost, fmt.Sprintf("/loads/%d/shipments", draft), fmt.Sprintf(`{"shipment_type":"DELIVERY","lines":[{"product_id":%d,"quantity":1}]}`, product)},
		{http.MethodPost, fmt.Sprintf("/loads/%d/ready", draft), ""},
		{http.MethodPost, fmt.Sprintf("/loads/%d/dispatch", ready), by},
		{http.MethodPost, fmt.Sprintf("/loads/%d/deliver", moving), "{}"},
		{http.MethodPost, "/routes", fmt.Sprintf(`{"load_id":%d}`, ready)},
		{http.MethodGet, fmt.Sprintf("/routes/%d", drawn), ""},
		{http.MethodGet, fmt.Sprintf("/routes/%d/metrics", drawn), ""},
		{http.MethodPost, fmt.Sprintf("/routes/%d/stops", drawn), `{"stop_sequence":2,"stop_type":"DELIVERY_POINT","customer_city":"Bogor"}`},
		{http.MethodPost, fmt.Sprintf("/routes/%d/optimize", drawn), ""},
		{http.MethodPost, fmt.Sprintf("/routes/%d/approve", better), ""},
		{http.MethodGet, fmt.Sprintf("/transfers/%d", written), ""},
		{http.MethodPost, fmt.Sprintf("/transfers/%d/lines", written), fmt.Sprintf(`{"product_id":%d,"quantity":"1"}`, product)},
		{http.MethodPost, fmt.Sprintf("/transfers/%d/approve", written), ""},
		{http.MethodPost, fmt.Sprintf("/transfers/%d/dispatch", approved), by},
		{http.MethodPost, fmt.Sprintf("/transfers/%d/receive", sent), "{}"},
	} {
		require.Equal(t, http.StatusNotFound, alone(request.method, request.path, request.body), "the module: %s %s", request.method, request.path)
		var code int
		if request.method == http.MethodGet {
			code = away.do(request.method, "/distribution"+request.path, nil, nil).Code
			require.Equal(t, http.StatusOK, home.do(request.method, "/distribution"+request.path, nil, nil).Code, request.path)
		} else {
			code = away.sendJSON(request.method, "/distribution"+request.path, request.body).Code
		}
		require.Contains(t, []int{http.StatusNotFound, http.StatusBadRequest}, code, "the application: %s %s", request.method, request.path)
		require.Equal(t, before, state(), "%s %s", request.method, request.path)
	}
	for _, list := range []string{"/loads", "/routes", "/transfers", "/planning/rules"} {
		require.NotContains(t, away.do(http.MethodGet, "/distribution"+list, nil, nil).Body.String(), f.suffix, list)
	}
}
