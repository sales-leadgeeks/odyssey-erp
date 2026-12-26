//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// tripSuite is a company with a warehouse, people who each do one thing with trips, and what a trip needs.
type tripSuite struct {
	*httpSuite
	company, customer, supplier, from, to int64
	people                                map[string]*sweepClient
}

func newTripSuite(t *testing.T) *tripSuite {
	f := &tripSuite{httpSuite: newHTTPSuiteFor(t, "full"), people: map[string]*sweepClient{}}
	f.company, f.customer, f.supplier = f.httpSuite.company("A")
	f.from, f.to = f.warehouse(f.company, "F"), f.warehouse(f.company, "T")
	for name, may := range map[string][]string{
		"fleet": {shared.PermLogisticsFleetManage}, "carriers": {shared.PermLogisticsCarrierManage}, "planner": {shared.PermLogisticsPlanManage}, "dispatcher": {shared.PermLogisticsDispatchManage},
		"payer": {shared.PermLogisticsFreightManage, shared.PermLogisticsPlanView}, "viewer": {shared.PermLogisticsPlanView, shared.PermLogisticsFleetView, shared.PermLogisticsCarrierView},
	} {
		f.user(name, f.company, may...)
		f.people[name] = f.signIn(name)
	}
	return f
}

func tripAt(trip int64) string { return fmt.Sprintf("/logistics/trips/%d", trip) }

// fill opens a page as somebody, changes what its form for path says, and sends it. It returns what the next page says.
func (f *tripSuite) fill(who, page, path string, change ...string) string {
	f.t.Helper()
	shown := f.people[who].do(http.MethodGet, page, nil, nil)
	require.Equal(f.t, http.StatusOK, shown.Code, page)
	form, found := formTo(f.t, shown.Body.String(), path)
	require.True(f.t, found, "%s finds no form for %s on %s", who, path, page)
	for i := 0; i < len(change); i += 2 {
		require.Contains(f.t, form, change[i])
		form.Set(change[i], change[i+1])
	}
	_, said := f.people[who].tell(path, form)
	return said
}

// step presses a button of the page of a trip.
func (f *tripSuite) step(who string, trip int64, name string, change ...string) string {
	f.t.Helper()
	return messages(f.fill(who, tripAt(trip), tripAt(trip)+"/"+name, change...))
}

func (f *tripSuite) vehicle(plate, weight string) int64 {
	f.t.Helper()
	change := []string{"license_plate", plate, "registration", plate + f.suffix, "type", "TRUCK", "max_weight", weight}
	if f.id(`SELECT COUNT(*) FROM fleets WHERE company_id=$1`, f.company) == 0 {
		change = append(change, "fleet_name", "Own vehicles")
	} else {
		change = append(change, "fleet_id", f.text(`SELECT MAX(id)::text FROM fleets WHERE company_id=$1`, f.company))
	}
	require.Contains(f.t, f.fill("fleet", "/logistics/fleet/new", "/logistics/fleet/new", change...), plate)
	return f.id(`SELECT id FROM vehicles WHERE company_id=$1 AND license_plate=$2`, f.company, plate)
}

func (f *tripSuite) driver(name string) int64 {
	f.t.Helper()
	require.Contains(f.t, f.fill("fleet", "/logistics/drivers/new", "/logistics/drivers/new", "code", name, "name", name, "licence", "SIM "+name, "licence_expires", shared.BusinessToday().Format(time.DateOnly)), "The driver was saved")
	return f.id(`SELECT id FROM drivers WHERE company_id=$1 AND driver_code=$2`, f.company, name)
}

func (f *tripSuite) plan(vehicle, driver int64) int64 {
	f.t.Helper()
	require.Contains(f.t, f.fill("planner", "/logistics/trips/new", "/logistics/trips/new", "vehicle_id", fmt.Sprint(vehicle), "driver_id", fmt.Sprint(driver), "origin_warehouse_id", fmt.Sprint(f.from)), "The trip was saved")
	return f.id(`SELECT MAX(id) FROM trips WHERE company_id=$1`, f.company)
}

// delivery is a delivery order that waits for transport.
func (f *tripSuite) delivery(number string) int64 {
	f.t.Helper()
	staff := f.id(`SELECT id FROM users WHERE LOWER(email)=LOWER($1)`, f.email("staffA"))
	order := f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,created_by) VALUES($1,$2,$3,CURRENT_DATE,$4) RETURNING id`, "SO"+number, f.company, f.customer, staff)
	return f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'CONFIRMED',$6) RETURNING id`, number, f.company, order, f.from, f.customer, staff)
}

// shipment is one that waits for transport, for a delivery or for none (0).
func (f *tripSuite) shipment(number string, delivery int64) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,delivery_order_id,created_by) SELECT $1,$2,'CONFIRMED','DELIVERY',NULLIF($3::bigint,0),MAX(id) FROM users RETURNING id`, f.company, number, delivery)
}

// load is one that waits for transport with shipments in it.
func (f *tripSuite) load(number string, shipments ...int64) int64 {
	f.t.Helper()
	id := f.id(`INSERT INTO loads(company_id,load_number,origin_warehouse_id,status,created_by) SELECT $1,$2,$3,'READY',MAX(id) FROM users RETURNING id`, f.company, number, f.from)
	for _, shipment := range shipments {
		f.exec(`INSERT INTO load_items(company_id,load_id,shipment_id,product_id,quantity) SELECT $1,$2,$3,MIN(id),1 FROM products`, f.company, id, shipment)
	}
	return id
}

// add sends a document for a trip as if the page had offered it.
func (f *tripSuite) add(trip int64, document string) string {
	f.t.Helper()
	_, said := f.people["planner"].tell(tripAt(trip)+"/stops", url.Values{"document": {document}, "once": {fmt.Sprint(time.Now().UnixNano())}})
	return messages(said)
}

// together sends forms to paths at the same moment, when all of them wait for a lock that this takes.
func (f *tripSuite) together(who, lock string, id int64, forms map[string]url.Values) {
	f.t.Helper()
	var sends []func()
	for path, form := range forms {
		client := f.signIn(who)
		sends = append(sends, func() { client.do(http.MethodPost, path, form, nil) })
	}
	f.queue(lock, id, sends...)
}

// queue does several things that wait for a lock that this takes. They get it in this order.
func (f *tripSuite) queue(lock string, id int64, sends ...func()) {
	f.t.Helper()
	busy, err := f.pool.Begin(f.t.Context())
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = busy.Rollback(context.Background()) }) // if it fails before the end, the pool can still close
	_, err = busy.Exec(f.t.Context(), lock, id)
	require.NoError(f.t, err)
	var wg sync.WaitGroup
	for i, send := range sends {
		wg.Go(send)
		require.Eventually(f.t, func() bool {
			return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == int64(i+1)
		}, 10*time.Second, 10*time.Millisecond)
	}
	require.NoError(f.t, busy.Commit(f.t.Context()))
	wg.Wait()
}

func (f *tripSuite) transfer(number string) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,status,created_by) SELECT $1,$2,$3,$4,'APPROVED',id FROM users WHERE LOWER(email)=LOWER($5) RETURNING id`, f.company, number, f.from, f.to, f.email("staffA"))
}

// how is the state of a trip and of its vehicle.
func (f *tripSuite) how(trip int64) string {
	return f.text(`SELECT t.status||' '||v.status FROM trips t JOIN vehicles v ON v.id=t.vehicle_id WHERE t.id=$1`, trip)
}

func (f *tripSuite) stops(trip int64) string {
	return f.text(`SELECT COALESCE(STRING_AGG(COALESCE(d.doc_number,t.transfer_number,p.location_city),' ' ORDER BY p.stop_sequence),'') FROM trip_stops p LEFT JOIN delivery_orders d ON d.id=p.delivery_order_id LEFT JOIN transfer_orders t ON t.id=p.transfer_order_id WHERE p.trip_id=$1`, trip)
}

func (f *tripSuite) stop(trip int64, place int) int64 {
	return f.id(`SELECT id FROM trip_stops WHERE trip_id=$1 ORDER BY stop_sequence OFFSET $2 LIMIT 1`, trip, place-1)
}

// TestATripFromPlanToReturn follows a trip on its pages: what it carries, when it left and came back, and what it cost.
func TestATripFromPlanToReturn(t *testing.T) {
	f := newTripSuite(t)
	trip := f.plan(f.vehicle("B 1 TRP", "1000"), f.driver("BUDI"))
	require.Regexp(t, `^TRP-\d{4}-\d{5}$`, f.text(`SELECT trip_number FROM trips WHERE id=$1`, trip))
	f.delivery("DO-1")
	moved := f.transfer("TO-1")
	require.Contains(t, f.step("planner", trip, "stops", "document", "DELIVERY DO-1", "weight", "600"), "The stop was added")
	f.step("planner", trip, "stops", "document", "TRANSFER TO-1", "weight", "300.5")
	f.step("planner", trip, "stops", "city", "Bogor")
	require.Equal(t, "DO-1 TO-1 Bogor", f.stops(trip))
	require.Contains(t, f.people["viewer"].do(http.MethodGet, "/logistics/trips?q=TO-1", nil, nil).Body.String(), "<td data-verbatim>DO-1, TO-1</td>")
	require.Contains(t, f.step("planner", trip, fmt.Sprintf("stops/%d/earlier", f.stop(trip, 3))), "The order was changed")
	require.Equal(t, "DO-1 Bogor TO-1", f.stops(trip))
	f.step("planner", trip, fmt.Sprintf("stops/%d/remove", f.stop(trip, 2)))
	require.Equal(t, "DO-1 TO-1", f.stops(trip))

	page := f.people["planner"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String()
	require.Contains(t, page, "900,5 kg")
	require.NotContains(t, page, tripAt(trip)+"/start", "who plans does not send it off")
	require.NotContains(t, page, `<option value="DELIVERY DO-1">`, "it is on this trip")
	require.Contains(t, f.step("dispatcher", trip, "start", "at", time.Now().Add(2*time.Hour).In(shared.BusinessLocation).Format("2006-01-02T15:04")), "still to come")
	left := time.Now().Add(-3 * time.Hour).In(shared.BusinessLocation)
	require.Contains(t, f.step("dispatcher", trip, "start", "at", left.Format("2006-01-02T15:04")), "The vehicle has left")
	require.Equal(t, "IN_PROGRESS IN_USE", f.how(trip))
	require.Equal(t, left.Format("2006-01-02 15:04"), f.text(`SELECT TO_CHAR(actual_start_at AT TIME ZONE $2,'YYYY-MM-DD HH24:MI') FROM trips WHERE id=$1`, trip, shared.BusinessLocation.String()))
	require.Equal(t, "CONFIRMED APPROVED", f.text(`SELECT (SELECT status::text FROM delivery_orders WHERE company_id=$1)||' '||(SELECT status FROM transfer_orders WHERE company_id=$1)`, f.company), "the goods leave with their own documents")
	page = f.people["dispatcher"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String()
	require.Equal(t, 2, strings.Count(page, "Not recorded as sent yet"))
	require.NotContains(t, page, tripAt(trip)+"/edit")

	arrive := fmt.Sprintf("stops/%d/arrive", f.stop(trip, 1))
	require.Contains(t, f.step("dispatcher", trip, arrive, "at", left.Add(-time.Hour).Format("2006-01-02T15:04")), "before the vehicle left")
	require.Contains(t, f.step("dispatcher", trip, arrive, "at", left.Add(2*time.Hour).Format("2006-01-02T15:04")), "The arrival was recorded")
	require.Contains(t, f.step("dispatcher", trip, "finish", "at", left.Add(time.Hour).Format("2006-01-02T15:04")), "before it was at its last stop")
	require.Contains(t, f.step("dispatcher", trip, "finish", "distance", "a lot"), "Enter a plain number")
	require.Equal(t, "IN_PROGRESS IN_USE", f.how(trip))

	require.Contains(t, f.step("dispatcher", trip, "costs", "kind", "TOLL", "amount", "12500.50"), "The cost was recorded")
	require.Contains(t, f.step("dispatcher", trip, "finish", "distance", "42.5", "fuel", "9"), "The vehicle is back")
	require.Equal(t, "COMPLETED AVAILABLE", f.how(trip))
	require.Contains(t, f.step("payer", trip, "costs", "kind", "FUEL", "amount", "90000", "note", "a full tank"), "The cost was recorded", "bills come later")
	f.step("payer", trip, "costs", "kind", "OTHER", "amount", "1")
	wrong := f.id(`SELECT id FROM trip_costs WHERE trip_id=$1 AND kind='OTHER'`, trip)
	f.step("payer", trip, fmt.Sprintf("costs/%d/remove", wrong))
	require.Equal(t, "102500.50", f.text(`SELECT SUM(amount)::text FROM trip_costs WHERE trip_id=$1`, trip))
	page = f.people["payer"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String()
	require.Contains(t, page, "102.500,50")
	require.Contains(t, page, "Cost removed", "the history keeps the mistake")
	require.NotContains(t, f.people["viewer"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String(), "102.500,50")
	require.NotContains(t, f.people["viewer"].do(http.MethodGet, "/logistics/trips", nil, nil).Body.String(), "102.500,50")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, f.company), "nothing is posted")

	// The transfer says who brings it.
	f.user("mover", f.company, shared.PermDistributionTransfersDispatch, shared.PermLogisticsPlanView)
	page = f.signIn("mover").do(http.MethodGet, transferPath(moved), nil, nil).Body.String()
	require.Contains(t, page, `href="`+tripAt(trip)+`"`)
	form, _ := formTo(t, page, transferPath(moved)+"/dispatch")
	require.Equal(t, f.text(`SELECT vehicle_id||' '||driver_id FROM trips WHERE id=$1`, trip), form.Get("vehicle_id")+" "+form.Get("driver_id"), "and offers the vehicle and the driver")
}

// TestATripThatCannotLeaveStays: each reason is said on the page, and nothing changes.
func TestATripThatCannotLeaveStays(t *testing.T) {
	f := newTripSuite(t)
	truck, budi := f.vehicle("B 1 TRP", "1000"), f.driver("BUDI")
	trip := f.plan(truck, budi)
	stays := func(why string) {
		t.Helper()
		require.Contains(t, f.step("dispatcher", trip, "start"), why)
		require.Equal(t, "PLANNED", f.text(`SELECT status FROM trips WHERE id=$1`, trip))
	}
	stays("Add what it carries")
	f.delivery("DO-1")
	f.step("planner", trip, "stops", "document", "DELIVERY DO-1", "weight", "1000.5")
	stays("this vehicle may carry 1000 kg")
	f.exec(`UPDATE trip_stops SET weight_kg=1000 WHERE trip_id=$1`, trip)
	f.fill("fleet", fmt.Sprintf("/logistics/vehicles/%d/edit", truck), fmt.Sprintf("/logistics/vehicles/%d/edit", truck), "status", "MAINTENANCE")
	stays("This vehicle is not available")
	f.fill("fleet", fmt.Sprintf("/logistics/vehicles/%d/edit", truck), fmt.Sprintf("/logistics/vehicles/%d/edit", truck), "status", "AVAILABLE")
	f.exec(`UPDATE drivers SET status='ON_LEAVE' WHERE id=$1`, budi)
	stays("This driver is not at work")
	f.exec(`UPDATE drivers SET status='ACTIVE',license_expires_at=$2 WHERE id=$1`, budi, shared.BusinessToday().AddDate(0, 0, -1))
	stays("The driving licence of this driver has expired")
	f.exec(`UPDATE drivers SET license_expires_at=$2 WHERE id=$1`, budi, shared.BusinessToday())

	// What one trip carries, uses or is driven by, another cannot at the same time.
	second := f.plan(truck, f.driver("SARI"))
	_, said := f.people["planner"].tell(tripAt(second)+"/stops", url.Values{"document": {"DELIVERY DO-1"}, "once": {"x"}})
	require.Contains(t, messages(said), "is on trip "+f.text(`SELECT trip_number FROM trips WHERE id=$1`, trip)+" already")
	f.step("planner", second, "stops", "city", "Bogor")
	require.Contains(t, f.step("dispatcher", trip, "start"), "The vehicle has left")
	require.Contains(t, f.step("dispatcher", second, "start"), "still on trip")
	other := f.plan(f.vehicle("B 2 TRP", ""), budi)
	f.step("planner", other, "stops", "city", "Bogor")
	require.Contains(t, f.step("dispatcher", other, "start"), "still on trip")

	// On the road a vehicle stays there, whatever its form says.
	f.people["fleet"].tell(fmt.Sprintf("/logistics/vehicles/%d/edit", truck), url.Values{"status": {"AVAILABLE"}})
	f.fill("fleet", fmt.Sprintf("/logistics/vehicles/%d/edit", truck), fmt.Sprintf("/logistics/vehicles/%d/edit", truck), "notes", "new tyres", "status", "AVAILABLE")
	require.Equal(t, "IN_USE new tyres", f.text(`SELECT status||' '||notes FROM vehicles WHERE id=$1`, truck))

	// What was cancelled is free again, and says why.
	f.step("dispatcher", trip, "finish")
	f.delivery("DO-2")
	f.step("planner", second, "stops", "document", "DELIVERY DO-2")
	f.transfer("TO-JNE")
	f.exec(`WITH c AS (INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) SELECT $1,'JNE','JNE',MAX(id),MAX(id) FROM users RETURNING id) UPDATE transfer_orders SET carrier_id=c.id FROM c WHERE company_id=$1`, f.company)
	_, said = f.people["planner"].tell(tripAt(second)+"/stops", url.Values{"document": {"TRANSFER TO-JNE"}, "once": {"y"}})
	require.Contains(t, messages(said), "does not wait for a vehicle of the company", "a carrier takes it")
	require.Contains(t, f.step("planner", second, "cancel", "reason", " "), "Give a reason")
	require.Contains(t, f.step("planner", second, "cancel", "reason", "the road is closed"), "The trip is cancelled")
	require.Contains(t, f.step("planner", other, "stops", "document", "DELIVERY DO-2"), "The stop was added")
	require.Contains(t, f.people["viewer"].do(http.MethodGet, tripAt(second), nil, nil).Body.String(), "the road is closed")
}

// TestTwoTripsDoNotLeaveWithOneVehicle, however fast two people are, and one trip leaves once.
func TestTwoTripsDoNotLeaveWithOneVehicle(t *testing.T) {
	f := newTripSuite(t)
	truck := f.vehicle("B 1 TRP", "")
	first, second := f.plan(truck, f.driver("BUDI")), f.plan(truck, f.driver("SARI"))
	f.delivery("DO-1")
	adds := map[int64]url.Values{}
	for _, trip := range []int64{first, second} {
		form, _ := formTo(t, f.people["planner"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String(), tripAt(trip)+"/stops")
		form.Set("document", "DELIVERY DO-1")
		adds[trip] = form
	}
	both := func(who, lock, step string, id int64, forms map[int64]url.Values) {
		t.Helper()
		at := map[string]url.Values{}
		for trip, form := range forms {
			at[tripAt(trip)+step] = form
		}
		f.together(who, lock, id, at)
	}
	both("planner", `SELECT 1 FROM delivery_orders WHERE company_id=$1 FOR UPDATE`, "/stops", f.company, adds)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM trip_stops WHERE company_id=$1`, f.company), "one of them carries it")

	f.exec(`INSERT INTO trip_stops(company_id,trip_id,stop_sequence,stop_type,location_city) SELECT company_id,id,9,'DELIVERY','Bogor' FROM trips WHERE company_id=$1`, f.company)
	starts := map[int64]url.Values{}
	for _, trip := range []int64{first, second} {
		starts[trip], _ = formTo(t, f.people["dispatcher"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String(), tripAt(trip)+"/start")
	}
	both("dispatcher", `SELECT 1 FROM vehicles WHERE id=$1 FOR UPDATE`, "/start", truck, starts)
	require.Equal(t, "IN_PROGRESS PLANNED", f.text(`SELECT STRING_AGG(status,' ' ORDER BY status) FROM trips WHERE company_id=$1`, f.company))

	// An old page does nothing.
	gone := f.id(`SELECT id FROM trips WHERE company_id=$1 AND status='IN_PROGRESS'`, f.company)
	_, said := f.people["dispatcher"].tell(tripAt(gone)+"/start", starts[gone])
	require.Contains(t, messages(said), "This trip has moved on")
	waits := f.id(`SELECT id FROM trips WHERE company_id=$1 AND status='PLANNED'`, f.company)
	form, _ := formTo(t, f.people["planner"].do(http.MethodGet, tripAt(waits), nil, nil).Body.String(), tripAt(waits)+"/cancel")
	f.exec(`UPDATE trips SET updated_at=clock_timestamp() WHERE id=$1`, waits)
	form.Set("reason", "old page")
	_, said = f.people["planner"].tell(tripAt(waits)+"/cancel", form)
	require.Contains(t, messages(said), "This trip has moved on")

	// A cost that is sent twice counts once.
	cost, _ := formTo(t, f.people["dispatcher"].do(http.MethodGet, tripAt(gone), nil, nil).Body.String(), tripAt(gone)+"/costs")
	cost.Set("amount", "5")
	f.atOnce("dispatcher", tripAt(gone)+"/costs", cost)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM trip_costs WHERE trip_id=$1`, gone))
	for _, amount := range []string{"0", "-5", "0.001", "x", ""} {
		cost, _ := formTo(t, f.people["dispatcher"].do(http.MethodGet, tripAt(gone), nil, nil).Body.String(), tripAt(gone)+"/costs")
		cost.Set("amount", amount)
		f.people["dispatcher"].tell(tripAt(gone)+"/costs", cost)
	}
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM trip_costs WHERE trip_id=$1`, gone))
}

// TestWhoDoesWhatWithTransport: every step needs its own permission, and nobody reaches another company's records.
func TestWhoDoesWhatWithTransport(t *testing.T) {
	f := newTripSuite(t)
	truck, budi := f.vehicle("B 1 TRP", ""), f.driver("BUDI")
	trip := f.plan(truck, budi)
	f.step("planner", trip, "stops", "city", "Bogor")
	require.Contains(t, f.fill("carriers", "/logistics/carriers/new", "/logistics/carriers/new", "code", "JNE", "name", "JNE Express", "supplier_id", fmt.Sprint(f.supplier)), "JNE Express")
	carrier := f.id(`SELECT id FROM carriers WHERE company_id=$1 AND supplier_id=$2`, f.company, f.supplier)
	fleet := f.id(`SELECT id FROM fleets WHERE company_id=$1`, f.company)
	shipment := f.id(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by) SELECT $1,'SHP-1','CONFIRMED','DELIVERY',MAX(id) FROM users RETURNING id`, f.company)
	f.exec(`INSERT INTO trip_costs(company_id,trip_id,kind,amount,spent_on,created_by) SELECT $1,$2,'TOLL',5,CURRENT_DATE,MAX(id) FROM users`, f.company, trip)
	stop, cost := f.stop(trip, 1), f.id(`SELECT id FROM trip_costs WHERE trip_id=$1`, trip)
	at := func(path string, id int64) string { return fmt.Sprintf(path, id) }
	routes := []struct {
		method, path string
		may          string // who may, among the people of the suite
	}{
		{"GET", "/logistics/carriers", "carriers viewer"}, {"GET", "/logistics/carriers/new", "carriers"}, {"POST", "/logistics/carriers/new", "carriers"},
		{"GET", at("/logistics/carriers/%d", carrier), "carriers viewer"}, {"GET", at("/logistics/carriers/%d/edit", carrier), "carriers"}, {"POST", at("/logistics/carriers/%d/edit", carrier), "carriers"},
		{"GET", "/logistics/fleet", "fleet viewer"}, {"GET", "/logistics/fleet/new", "fleet"}, {"POST", "/logistics/fleet/new", "fleet"},
		{"GET", at("/logistics/vehicles/%d", truck), "fleet viewer"}, {"GET", at("/logistics/vehicles/%d/edit", truck), "fleet"}, {"POST", at("/logistics/vehicles/%d/edit", truck), "fleet"},
		{"GET", "/logistics/fleets", "fleet viewer"}, {"GET", "/logistics/fleets/new", "fleet"}, {"POST", "/logistics/fleets/new", "fleet"}, {"GET", at("/logistics/fleets/%d/edit", fleet), "fleet"}, {"POST", at("/logistics/fleets/%d/edit", fleet), "fleet"},
		{"GET", "/logistics/drivers", "fleet viewer"}, {"GET", "/logistics/drivers/new", "fleet"}, {"POST", "/logistics/drivers/new", "fleet"},
		{"GET", at("/logistics/drivers/%d", budi), "fleet viewer"}, {"GET", at("/logistics/drivers/%d/edit", budi), "fleet"}, {"POST", at("/logistics/drivers/%d/edit", budi), "fleet"},
		{"GET", "/logistics/trips", "planner dispatcher payer viewer"}, {"GET", "/logistics/trips/new", "planner"}, {"POST", "/logistics/trips/new", "planner"},
		{"GET", tripAt(trip), "planner dispatcher payer viewer"}, {"GET", tripAt(trip) + "/edit", "planner"}, {"POST", tripAt(trip) + "/edit", "planner"},
		{"POST", tripAt(trip) + "/stops", "planner"}, {"POST", tripAt(trip) + at("/stops/%d/earlier", stop), "planner"}, {"POST", tripAt(trip) + "/cancel", "planner"},
		{"POST", tripAt(trip) + "/finish", "dispatcher"}, {"POST", tripAt(trip) + at("/stops/%d/arrive", stop), "dispatcher"}, {"POST", tripAt(trip) + "/costs", "dispatcher payer"},
		{"GET", "/logistics/shipments", "planner dispatcher payer viewer"}, {"GET", at("/logistics/shipments/%d", shipment), "planner dispatcher payer viewer"}, {"POST", at("/logistics/shipments/%d/order", shipment), "planner"},
		// These change the trip, so they come last.
		{"POST", tripAt(trip) + at("/costs/%d/remove", cost), "dispatcher payer"}, {"POST", tripAt(trip) + at("/stops/%d/remove", stop), "planner"}, {"POST", tripAt(trip) + "/start", "dispatcher"},
	}
	stranger, _, _ := f.httpSuite.company("B")
	_, outsider := f.everything("outsider", stranger)
	for _, route := range routes {
		if strings.ContainsAny(route.path, "0123456789") {
			require.Equal(t, http.StatusNotFound, outsider.do(route.method, route.path, url.Values{}, nil).Code, "another company: %s %s", route.method, route.path)
		}
		for who, client := range f.people {
			code := client.do(route.method, route.path, url.Values{}, nil).Code
			if strings.Contains(" "+route.may+" ", " "+who+" ") {
				require.NotContains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError}, code, "%s: %s %s", who, route.method, route.path)
			} else {
				require.Equal(t, http.StatusForbidden, code, "%s: %s %s", who, route.method, route.path)
			}
		}
	}

	// Nor do they get into a form.
	alien, _, theirs := f.httpSuite.company("C")
	yard, _ := f.warehouse(alien, "Y"), theirs
	foreignFleet := f.id(`INSERT INTO fleets(company_id,fleet_name,fleet_code,fleet_type,created_by) SELECT $1,'Theirs','THEIRS','OWN',MAX(id) FROM users RETURNING id`, alien)
	foreignTruck := f.id(`INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,created_by) SELECT $1,$2,'THEIRS','THEIRS','VAN',MAX(id) FROM users RETURNING id`, alien, foreignFleet)
	foreignDriver := f.id(`INSERT INTO drivers(company_id,driver_code,driver_name,license_number,license_class,created_by) SELECT $1,'THEIRS','Theirs','THEIRS','B',MAX(id) FROM users RETURNING id`, alien)
	for _, attempt := range []struct{ who, path, field, value string }{
		{"carriers", "/logistics/carriers/new", "supplier_id", fmt.Sprint(theirs)}, {"fleet", "/logistics/fleet/new", "fleet_id", fmt.Sprint(foreignFleet)}, {"fleet", "/logistics/fleets/new", "warehouse_id", fmt.Sprint(yard)},
		{"planner", "/logistics/trips/new", "vehicle_id", fmt.Sprint(foreignTruck)}, {"planner", "/logistics/trips/new", "driver_id", fmt.Sprint(foreignDriver)}, {"planner", "/logistics/trips/new", "origin_warehouse_id", fmt.Sprint(yard)},
	} {
		require.Equal(t, http.StatusBadRequest, f.people[attempt.who].do(http.MethodPost, attempt.path, url.Values{attempt.field: {attempt.value}}, nil).Code, attempt.field)
	}
}

// TestAShipmentHasAnOrder: it is chosen on the page of the shipment, among those of the company.
func TestAShipmentHasAnOrder(t *testing.T) {
	f := newTripSuite(t)
	shipment := f.id(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by) SELECT $1,'SHP-1','CONFIRMED','DELIVERY',MAX(id) FROM users RETURNING id`, f.company)
	path := fmt.Sprintf("/logistics/shipments/%d", shipment)
	delivery, transfer := f.delivery("DO-1"), f.transfer("TO-1")
	order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-1',$1,'APPROVED',$2) RETURNING id`, f.supplier, f.company)
	linked := func() string {
		return f.text(`SELECT COALESCE(delivery_order_id,0)||' '||COALESCE(transfer_order_id,0)||' '||COALESCE(po_id,0) FROM shipments WHERE id=$1`, shipment)
	}
	for choice, want := range map[string]string{"DELIVERY DO-1": fmt.Sprintf("%d 0 0", delivery), "TRANSFER TO-1": fmt.Sprintf("0 %d 0", transfer), "PURCHASE PO-1": fmt.Sprintf("0 0 %d", order)} {
		require.Contains(t, messages(f.fill("planner", path, path+"/order", "order", choice)), "The shipment was saved")
		require.Equal(t, want, linked())
		number := strings.Fields(choice)[1]
		require.Contains(t, f.people["viewer"].do(http.MethodGet, path, nil, nil).Body.String(), number)
		require.Contains(t, f.people["viewer"].do(http.MethodGet, "/logistics/shipments?q="+number, nil, nil).Body.String(), "SHP-1", "and it is found by it")
	}
	f.fill("planner", path, path+"/order", "order", "")
	require.Equal(t, "0 0 0", linked())
	stranger, customer, _ := f.httpSuite.company("B")
	f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,created_by) SELECT 'SO-B',$1,$2,CURRENT_DATE,MAX(id) FROM users`, stranger, customer)
	f.exec(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) SELECT 'DO-B',$1,(SELECT MAX(id) FROM sales_orders WHERE company_id=$1),$3,$2,CURRENT_DATE,'CONFIRMED',MAX(id) FROM users`, stranger, customer, f.warehouse(stranger, "B"))
	f.people["planner"].tell(path+"/order", url.Values{"order": {"DELIVERY DO-B"}})
	require.Equal(t, "0 0 0", linked(), "an order of another company is no choice")
}

// TestTheFirstVehicleOfACompanyInTheCoreRelease: that release has a form for a vehicle and one for a trip, but none for a
// fleet, so the first vehicle brings its fleet along, and no link leads to a page that is not there.
func TestTheFirstVehicleOfACompanyInTheCoreRelease(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	_, c := f.everything("everybody", company)
	form, found := formTo(t, c.do(http.MethodGet, "/logistics/fleet/new", nil, nil).Body.String(), "/logistics/fleet/new")
	require.True(t, found)
	require.NotContains(t, form, "fleet_id", "it has none to offer")
	for field, value := range map[string]string{"license_plate": "B 1 CORE", "registration": "CORE", "type": "VAN", "fleet_name": "Our fleet"} {
		form.Set(field, value)
	}
	code, said := c.tell("/logistics/fleet/new", form)
	require.Equal(t, http.StatusSeeOther, code, messages(said))
	require.Contains(t, said, "B 1 CORE")
	require.Contains(t, said, "Our fleet")
	require.Equal(t, "Our fleet AVAILABLE", f.text(`SELECT g.fleet_name||' '||v.status FROM vehicles v JOIN fleets g ON g.id=v.fleet_id WHERE v.company_id=$1`, company))
	driver := f.id(`INSERT INTO drivers(company_id,driver_code,driver_name,license_number,license_class,created_by) SELECT $1,'BUDI','Budi','SIM','B',MAX(id) FROM users RETURNING id`, company)
	form, _ = formTo(t, c.do(http.MethodGet, "/logistics/trips/new", nil, nil).Body.String(), "/logistics/trips/new")
	form.Set("vehicle_id", f.text(`SELECT id::text FROM vehicles WHERE company_id=$1`, company))
	form.Set("driver_id", fmt.Sprint(driver))
	code, said = c.tell("/logistics/trips/new", form)
	require.Equal(t, http.StatusSeeOther, code, messages(said))
	require.Contains(t, said, f.text(`SELECT trip_number FROM trips WHERE company_id=$1`, company))
	for _, page := range []string{"/logistics/fleet", "/logistics/trips", "/logistics/freight", "/logistics/rate-cards"} {
		body := c.do(http.MethodGet, page, nil, nil).Body.String()
		for _, missing := range []string{"/logistics/vehicles", "/logistics/fleets", "/logistics/drivers", "/logistics/carriers", "/logistics/shipments", "/logistics/trips/1", "/logistics/rate-cards/new"} {
			require.NotContains(t, body, `href="`+missing, page)
		}
	}
}

// TestFreightNamesItsCarrier: rates are for a carrier or for all of them, and pages show names and numbers, not ids.
func TestFreightNamesItsCarrier(t *testing.T) {
	f := newTripSuite(t)
	f.fill("carriers", "/logistics/carriers/new", "/logistics/carriers/new", "code", "JNE", "name", "JNE Express")
	carrier := f.id(`SELECT id FROM carriers WHERE company_id=$1`, f.company)
	const form = "/logistics/rate-cards/new"
	rate := []string{"origin_city", "Jakarta", "origin_country", "Indonesia", "destination_city", "Solo", "destination_country", "Indonesia", "base_rate", "1250.50"}
	f.fill("payer", form, form, append(rate, "carrier_id", fmt.Sprint(carrier))...)
	f.fill("payer", form, form, rate...)
	page := f.people["payer"].do(http.MethodGet, "/logistics/rate-cards", nil, nil).Body.String()
	require.Equal(t, 1, strings.Count(page, "JNE Express"))
	require.Equal(t, 1, strings.Count(page, "All of them"))
	require.Contains(t, page, "1.250,50")

	shipment := f.id(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by) SELECT $1,'SHP-1','CONFIRMED','DELIVERY',MAX(id) FROM users RETURNING id`, f.company)
	charge := f.id(`INSERT INTO freight_charges(company_id,shipment_id,carrier_id,origin_city,destination_city,base_charge,freight_total,currency,status,created_by) SELECT $1,$2,$3,'Jakarta','Solo',5000,5000,'IDR','CALCULATED',MAX(id) FROM users RETURNING id`, f.company, shipment, carrier)
	page = f.people["payer"].do(http.MethodGet, "/logistics/freight", nil, nil).Body.String()
	require.Contains(t, page, fmt.Sprintf(`<a href="/logistics/shipments/%d">SHP-1</a>`, shipment))
	require.Contains(t, page, "JNE Express")
	f.fill("payer", "/logistics/freight", fmt.Sprintf("/logistics/freight/%d/invoice", charge))
	require.Equal(t, "INVOICED", f.text(`SELECT status FROM freight_charges WHERE id=$1`, charge))
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, f.company), "as the page says")

	// Below /api it is the company of the rate card that counts, not that of another record with the same id in the old
	// table of rates.
	stranger := f.id(`INSERT INTO companies(code,name) VALUES('X'||$1,'X') RETURNING id`, f.suffix)
	_, outsider := f.everything("outsider", stranger)
	id := f.id(`SELECT MAX(id) FROM rate_cards WHERE company_id=$1`, f.company)
	f.exec(`WITH c AS (INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) SELECT $1,'X','X',MAX(id),MAX(id) FROM users RETURNING id)
		INSERT INTO carrier_rate_cards(id,company_id,carrier_id,route_from_city,route_to_city,weight_from,weight_to,volume_from,volume_to,rate_per_unit,rate_unit,effective_from) SELECT $2,$1,id,'A','B',0,1,0,1,1,'KG',CURRENT_DATE FROM c`, stranger, id)
	card := fmt.Sprintf("/api/freight/rate-cards/%d", id)
	require.Equal(t, http.StatusOK, f.people["payer"].do(http.MethodGet, card, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, outsider.do(http.MethodGet, card, nil, nil).Code)
}

// TestTheSameGoodsGoOnce, whichever of their documents a trip names: the delivery, a shipment of it, or the load.
func TestTheSameGoodsGoOnce(t *testing.T) {
	f := newTripSuite(t)
	first, second := f.plan(f.vehicle("B 1 TRP", ""), f.driver("BUDI")), f.plan(f.vehicle("B 2 TRP", ""), f.driver("SARI"))
	delivery := f.delivery("DO-1")
	shipment := f.shipment("SHP-1", delivery)
	f.load("LOAD-1", shipment)
	// Another part of the same delivery is other goods.
	other := f.shipment("SHP-2", delivery)
	f.load("LOAD-2", other)
	for _, test := range []struct {
		takes         string
		refused, goes []string
	}{
		{"DELIVERY DO-1", []string{"SHIPMENT SHP-1", "LOAD LOAD-1", "SHIPMENT SHP-2", "LOAD LOAD-2", "DELIVERY DO-1"}, nil},
		{"SHIPMENT SHP-1", []string{"DELIVERY DO-1", "LOAD LOAD-1", "SHIPMENT SHP-1"}, []string{"LOAD LOAD-2"}},
		{"LOAD LOAD-1", []string{"DELIVERY DO-1", "SHIPMENT SHP-1", "LOAD LOAD-1"}, []string{"SHIPMENT SHP-2"}},
	} {
		require.Contains(t, f.add(first, test.takes), "The stop was added", test.takes)
		page := f.people["planner"].do(http.MethodGet, tripAt(second), nil, nil).Body.String()
		for _, document := range test.refused {
			require.NotContains(t, page, `<option value="`+document+`">`, "%s is with %s", document, test.takes)
			for _, trip := range []int64{second, first} { // nor twice on the same one
				require.Contains(t, f.add(trip, document), "is on trip "+f.text(`SELECT trip_number FROM trips WHERE id=$1`, first), "%s with %s", document, test.takes)
			}
		}
		for _, document := range test.goes {
			require.Contains(t, f.add(second, document), "The stop was added", "%s with %s", document, test.takes)
		}
		f.exec(`DELETE FROM trip_stops WHERE company_id=$1`, f.company)
	}

	// Two people at the same moment, with two of the documents.
	forms := map[string]url.Values{}
	for trip, document := range map[int64]string{first: "DELIVERY DO-1", second: "LOAD LOAD-1"} {
		forms[tripAt(trip)+"/stops"] = url.Values{"document": {document}, "once": {document}}
	}
	f.together("planner", `SELECT 1 FROM shipments WHERE id=$1 FOR UPDATE`, shipment, forms)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM trip_stops WHERE company_id=$1`, f.company))
	f.exec(`DELETE FROM trip_stops WHERE company_id=$1`, f.company)

	// A shipment that was cancelled stays in its load, and is not carried with it.
	f.add(first, "LOAD LOAD-1")
	f.exec(`UPDATE shipments SET status='CANCELLED' WHERE id=$1`, shipment)
	require.Contains(t, f.people["planner"].do(http.MethodGet, tripAt(second), nil, nil).Body.String(), `<option value="DELIVERY DO-1">`)
	require.Contains(t, f.add(second, "DELIVERY DO-1"), "The stop was added")
	f.exec(`DELETE FROM trip_stops WHERE company_id=$1`, f.company)

	// Saying later that a shipment belongs to a delivery does not put it on two trips.
	single := f.shipment("SHP-3", 0)
	f.delivery("DO-3")
	f.add(first, "SHIPMENT SHP-3")
	f.add(second, "DELIVERY DO-3")
	link := fmt.Sprintf("/logistics/shipments/%d/order", single)
	_, said := f.people["planner"].tell(link, url.Values{"order": {"DELIVERY DO-3"}})
	require.Contains(t, messages(said), "are on trips already, each by itself")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(delivery_order_id) FROM shipments WHERE id=$1`, single))
	f.exec(`DELETE FROM trip_stops WHERE trip_id=$1`, second)
	_, said = f.people["planner"].tell(link, url.Values{"order": {"DELIVERY DO-3"}})
	require.Contains(t, messages(said), "The shipment was saved")
	require.Contains(t, f.add(second, "DELIVERY DO-3"), "is on trip")
}

// TestALoadLeavesWhileItsOrderGoesOnATrip: sending a load changes its shipments more than once, and each time after the
// first the database looks at their orders again. Whoever holds such an order and waits for the shipment must not stop that.
func TestALoadLeavesWhileItsOrderGoesOnATrip(t *testing.T) {
	f := newTripSuite(t)
	trip := f.plan(f.vehicle("B 1 TRP", ""), f.driver("BUDI"))
	carrier := f.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) SELECT $1,'JNE','JNE',MAX(id),MAX(id) FROM users RETURNING id`, f.company)
	_, sender := f.everything("sender", f.company)
	planner := f.people["planner"]
	for i, kind := range []string{"DELIVERY", "TRANSFER", "DELIVERY", "TRANSFER"} {
		number := fmt.Sprint("DOC-", i)
		shipment := f.shipment(fmt.Sprint("SHP-", i), 0)
		column, order := "delivery_order_id", int64(0)
		if kind == "TRANSFER" {
			column, order = "transfer_order_id", f.transfer(number)
		} else {
			order = f.delivery(number)
		}
		f.exec(`UPDATE shipments SET `+column+`=$2 WHERE id=$1`, shipment, order)
		load := f.load(fmt.Sprint("LOAD-", i), shipment)
		path, form, done := tripAt(trip)+"/stops", url.Values{"document": {kind + " " + number}, "once": {number}}, "The stop was added"
		if i >= 2 {
			path, form, done = fmt.Sprintf("/logistics/shipments/%d/order", shipment), url.Values{"order": {kind + " " + number}}, "The shipment was saved"
		}
		var sent, said string
		f.queue(`SELECT 1 FROM shipments WHERE id=$1 FOR UPDATE`, shipment, func() {
			sent = sender.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/loads/%d/dispatch", load), fmt.Sprintf(`{"carrier_id":%d,"carrier_service_type":"EXPRESS"}`, carrier)).Body.String()
		}, func() { _, said = planner.tell(path, form) })
		require.Equal(t, "IN_TRANSIT IN_TRANSIT", f.text(`SELECT l.status||' '||s.status FROM loads l,shipments s WHERE l.id=$1 AND s.id=$2`, load, shipment), "%s: %s", path, sent)
		require.Contains(t, messages(said), done, "%s %s", path, kind)
	}
}

// TestFormsOfferEverything that can be chosen, however much there is, and what a trip has already.
func TestFormsOfferEverything(t *testing.T) {
	f := newTripSuite(t)
	truck, budi := f.vehicle("B 0 TRP", ""), f.driver("AAN")
	trip := f.plan(truck, budi)
	f.exec(`INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,created_by) SELECT company_id,fleet_id,'V'||n,'Z '||LPAD(n::text,3,'0')||' TRP','VAN',created_by FROM vehicles,generate_series(1,60) n WHERE id=$1`, truck)
	f.exec(`INSERT INTO drivers(company_id,driver_code,driver_name,license_number,license_class,created_by) SELECT company_id,'D'||n,'Zaki '||LPAD(n::text,3,'0'),'S'||n,'B',created_by FROM drivers,generate_series(1,60) n WHERE id=$1`, budi)
	f.delivery("DO-0")
	f.exec(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by) SELECT 'DO-X'||n,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,status,created_by FROM delivery_orders,generate_series(1,520) n WHERE company_id=$1 AND doc_number='DO-0'`, f.company)
	f.transfer("TO-1")
	f.load("LOAD-1", f.shipment("SHP-1", 0))
	page := f.people["planner"].do(http.MethodGet, "/logistics/trips/new", nil, nil).Body.String()
	require.Contains(t, page, "Z 060 TRP")
	require.Contains(t, page, "Zaki 060")
	page = f.people["planner"].do(http.MethodGet, tripAt(trip), nil, nil).Body.String()
	for _, document := range []string{"DELIVERY DO-0", "DELIVERY DO-X1", "TRANSFER TO-1", "LOAD LOAD-1"} {
		require.Contains(t, page, `<option value="`+document+`">`)
	}
	page = f.people["planner"].do(http.MethodGet, fmt.Sprintf("/logistics/shipments/%d", f.id(`SELECT id FROM shipments WHERE company_id=$1`, f.company)), nil, nil).Body.String()
	require.Contains(t, page, `<option value="DELIVERY DO-0">`, "the oldest one")

	// A vehicle and a driver that no new trip can have stay on the form of one that has them.
	f.exec(`UPDATE vehicles SET status='RETIRED' WHERE id=$1`, truck)
	f.exec(`UPDATE drivers SET status='TERMINATED' WHERE id=$1`, budi)
	form, _ := formTo(t, f.people["planner"].do(http.MethodGet, tripAt(trip)+"/edit", nil, nil).Body.String(), tripAt(trip)+"/edit")
	require.Equal(t, fmt.Sprint(truck, " ", budi), form.Get("vehicle_id")+" "+form.Get("driver_id"))
	require.NotContains(t, f.people["planner"].do(http.MethodGet, "/logistics/trips/new", nil, nil).Body.String(), "B 0 TRP")
}

// TestOnlyATripPutsAVehicleOnTheRoad: no form does, neither that of a new vehicle nor one that was opened before the trip
// came back.
func TestOnlyATripPutsAVehicleOnTheRoad(t *testing.T) {
	f := newTripSuite(t)
	truck := f.vehicle("B 1 TRP", "")
	form, _ := formTo(t, f.people["fleet"].do(http.MethodGet, "/logistics/fleet/new", nil, nil).Body.String(), "/logistics/fleet/new")
	for field, value := range map[string]string{"license_plate": "B 2 TRP", "registration": "TWO", "fleet_id": f.text(`SELECT fleet_id::text FROM vehicles WHERE id=$1`, truck), "status": "IN_USE"} {
		form.Set(field, value)
	}
	require.Equal(t, http.StatusBadRequest, f.people["fleet"].do(http.MethodPost, "/logistics/fleet/new", form, nil).Code)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM vehicles WHERE company_id=$1`, f.company))

	trip := f.plan(truck, f.driver("BUDI"))
	f.step("planner", trip, "stops", "city", "Bogor")
	f.step("dispatcher", trip, "start")
	path := fmt.Sprintf("/logistics/vehicles/%d/edit", truck)
	form, _ = formTo(t, f.people["fleet"].do(http.MethodGet, path, nil, nil).Body.String(), path)
	require.Equal(t, "IN_USE", form.Get("status"))
	form.Set("notes", "new tyres")
	// The trip comes back while the form is on its way: the update of the vehicle is what it waits for.
	f.together("fleet", `UPDATE vehicles SET status='AVAILABLE' WHERE id=$1`, truck, map[string]url.Values{path: form})
	require.Equal(t, "AVAILABLE new tyres", f.text(`SELECT status||' '||notes FROM vehicles WHERE id=$1`, truck))
}

// TestPlansThatCannotComeTrue are refused with the reason.
func TestPlansThatCannotComeTrue(t *testing.T) {
	f := newTripSuite(t)
	truck, budi, sari := f.vehicle("B 1 TRP", ""), f.driver("BUDI"), f.driver("SARI")
	at := func(hours int) string {
		return time.Now().Add(time.Duration(hours) * time.Hour).In(shared.BusinessLocation).Format("2006-01-02T15:04")
	}
	form := func(vehicle, driver int64, from, to int) []string {
		return []string{"vehicle_id", fmt.Sprint(vehicle), "driver_id", fmt.Sprint(driver), "planned_start", at(from), "planned_end", at(to)}
	}
	const page = "/logistics/trips/new"
	require.Contains(t, f.fill("planner", page, page, form(truck, budi, 1, 5)...), "The trip was saved")
	first := f.id(`SELECT id FROM trips WHERE company_id=$1`, f.company)
	require.Contains(t, f.fill("planner", page, page, form(truck, sari, 4, 8)...), "is planned for "+f.text(`SELECT trip_number FROM trips WHERE id=$1`, first))
	require.Contains(t, f.fill("planner", page, page, form(f.vehicle("B 2 TRP", ""), budi, 0, 2)...), "is planned for")
	require.Contains(t, f.fill("planner", page, page, form(truck, sari, 5, 8)...), "The trip was saved", "one after the other")
	require.Contains(t, f.fill("planner", tripAt(first)+"/edit", tripAt(first)+"/edit", form(truck, budi, 2, 5)...), "The trip was saved", "it does not stand in its own way")

	// What was cancelled does not go along.
	f.delivery("DO-1")
	f.step("planner", first, "stops", "document", "DELIVERY DO-1")
	f.exec(`UPDATE delivery_orders SET status='CANCELLED' WHERE company_id=$1`, f.company)
	require.Contains(t, f.people["planner"].do(http.MethodGet, tripAt(first), nil, nil).Body.String(), "Take it off before it leaves")
	require.Contains(t, f.step("dispatcher", first, "start"), "Cancelled by now, take it off this trip: DO-1")

	// Numbers that no column holds are refused with words, and so is a cost of a trillion.
	for _, field := range []string{"max_weight", "max_volume"} {
		require.Contains(t, f.fill("fleet", fmt.Sprintf("/logistics/vehicles/%d/edit", truck), fmt.Sprintf("/logistics/vehicles/%d/edit", truck), field, "9999999"), "too small or too large")
	}
	require.Contains(t, f.fill("fleet", fmt.Sprintf("/logistics/vehicles/%d/edit", truck), fmt.Sprintf("/logistics/vehicles/%d/edit", truck), "max_weight", "0.001"), "too small or too large", "it would be nothing")
	f.step("planner", first, fmt.Sprintf("stops/%d/remove", f.stop(first, 1)))
	f.step("planner", first, "stops", "city", "Bogor")
	require.Contains(t, f.step("dispatcher", first, "start"), "The vehicle has left")
	require.Contains(t, f.step("dispatcher", first, "costs", "amount", "9999999999999"), "too large")
	require.Contains(t, f.step("dispatcher", first, "finish", "fuel", "1000000"), "too small or too large")
	require.NotContains(t, f.people["dispatcher"].do(http.MethodGet, tripAt(first), nil, nil).Body.String(), `max="`, "the page may have been open for hours")

	// Afterwards nobody says that the vehicle has left at a time when it was on this trip.
	require.Contains(t, f.step("dispatcher", first, "finish"), "The vehicle is back")
	next := f.plan(truck, sari)
	f.step("planner", next, "stops", "city", "Bogor")
	f.exec(`UPDATE trips SET actual_start_at=NOW()-INTERVAL '5 hours',actual_end_at=NOW()-INTERVAL '2 hours' WHERE id=$1`, first)
	require.Contains(t, f.step("dispatcher", next, "start", "at", at(-3)), "was still on trip "+f.text(`SELECT trip_number FROM trips WHERE id=$1`, first))
	require.Contains(t, f.step("dispatcher", next, "start", "at", at(-2)), "The vehicle has left", "in the minute in which it was back")

	// A carrier that is suspended takes no transfer, whatever the form sends.
	carrier := f.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,status,created_by,updated_by) SELECT $1,'JNE','JNE','SUSPENDED',MAX(id),MAX(id) FROM users RETURNING id`, f.company)
	transfer := f.transfer("TO-1")
	f.user("mover", f.company, shared.PermDistributionTransfersDispatch)
	_, said := f.signIn("mover").tell(transferPath(transfer)+"/dispatch", url.Values{"version": {f.text(`SELECT EXTRACT(EPOCH FROM updated_at)::text FROM transfer_orders WHERE id=$1`, transfer)}, "carrier_id": {fmt.Sprint(carrier)}})
	require.Contains(t, messages(said), "cannot be used now")
}

// TestLinksOpenForWhoSeesThem: no page leads to one that is refused.
func TestLinksOpenForWhoSeesThem(t *testing.T) {
	f := newTripSuite(t)
	truck, budi := f.vehicle("B 1 TRP", ""), f.driver("BUDI")
	trip := f.plan(truck, budi)
	f.step("planner", trip, "stops", "city", "Bogor")
	f.step("dispatcher", trip, "start")
	f.user("mechanic", f.company, shared.PermLogisticsFleetView)
	f.user("clerk", f.company, shared.PermLogisticsFreightManage)
	link := `href="` + tripAt(trip) + `"`
	for _, page := range []string{"/logistics/fleet", fmt.Sprintf("/logistics/vehicles/%d", truck), "/logistics/drivers", fmt.Sprintf("/logistics/drivers/%d", budi)} {
		body := f.signIn("mechanic").do(http.MethodGet, page, nil, nil).Body.String()
		require.Contains(t, body, f.text(`SELECT trip_number FROM trips WHERE id=$1`, trip), page)
		require.NotContains(t, body, link, page)
	}
	f.people["clerk"] = f.signIn("clerk")
	transfer := f.transfer("TO-1")
	f.delivery("DO-1")
	carrying := f.plan(f.vehicle("B 2 TRP", ""), f.driver("SARI"))
	for _, document := range []string{"DELIVERY DO-1", "TRANSFER TO-1"} {
		f.add(carrying, document)
	}
	f.user("mover", f.company, shared.PermDistributionTransfersReceive)
	f.user("both", f.company, shared.PermDistributionTransfersReceive, shared.PermDeliveryOrderView, shared.PermLogisticsPlanView)
	for who, opens := range map[string]bool{"clerk": false, "mover": false, "both": true} {
		client := f.signIn(who)
		for page, links := range map[string][]string{tripAt(carrying): {"/distribution/transfers/", "/delivery/orders/"}, transferPath(transfer): {tripAt(carrying)}} {
			shown := client.do(http.MethodGet, page, nil, nil)
			if shown.Code == http.StatusForbidden {
				continue
			}
			for _, link := range links {
				require.Equal(t, opens, strings.Contains(shown.Body.String(), `href="`+link), "%s: %s on %s", who, link, page)
			}
		}
	}
	require.Contains(t, f.step("clerk", trip, "costs", "amount", "5"), "The cost was recorded", "they find the trip that the cost is for")
}
