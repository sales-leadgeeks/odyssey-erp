//go:build integration

package main

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// loadSuite is a company whose goods leave in loads: with stock, two customers, a trip, a carrier, and people who each do
// one thing.
type loadSuite struct {
	*transferSuite
	trips         *tripSuite
	shop, stall   int64 // customers
	carrier, trip int64
	seller        *sweepClient
}

func newLoadSuite(t *testing.T) *loadSuite {
	f := &loadSuite{transferSuite: newTransferSuite(t)}
	f.loss = f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,'EXPENSE') RETURNING id`, "SOLD"+f.suffix[8:]) // what the ledger of this suite shows last
	f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('AR','ar.return.cogs',$1,$2)`, f.loss, f.company)
	f.shop = f.id(`INSERT INTO customers(code,name,company_id,address_line1,city,postal_code,created_by) VALUES($1,'Toko Satu',$2,'Jl. Melati 1','Bogor','16111',$3) RETURNING id`, "K1"+f.suffix, f.company, f.staff())
	f.stall = f.id(`INSERT INTO customers(code,name,company_id,city,created_by) VALUES($1,'Warung Dua',$2,'Bekasi',$3) RETURNING id`, "K2"+f.suffix, f.company, f.staff())
	for name, may := range map[string][]string{
		"loader": {shared.PermDistributionLoadsCreate, shared.PermDistributionRoutesCreate}, "watcher": {shared.PermDistributionLoadsView}, "ruler": {shared.PermDistributionPlanningManage}, "router": {shared.PermDistributionLoadsView, shared.PermDistributionRoutesOptimize}, "payer": {shared.PermDistributionLoadsView, shared.PermLogisticsFreightManage},
		"dispatcher": {shared.PermDistributionLoadsDispatch, shared.PermDeliveryOrderShip, shared.PermDistributionTransfersDispatch}, "half": {shared.PermDistributionLoadsDispatch, shared.PermDeliveryOrderShip},
		"planner": {shared.PermDistributionLoadsView, shared.PermLogisticsPlanManage, shared.PermLogisticsDispatchManage}, "fleet": {shared.PermLogisticsFleetManage},
		"deliverer": {shared.PermDistributionLoadsView, shared.PermDeliveryOrderComplete}, "storekeeper": {shared.PermDistributionLoadsView, shared.PermDistributionTransfersReceive},
	} {
		f.user(name, f.company, may...)
		f.people[name] = f.signIn(name)
	}
	_, f.seller = f.everything("seller", f.company)
	f.trips = &tripSuite{httpSuite: f.httpSuite, company: f.company, from: f.from, people: f.people}
	f.trip = f.trips.plan(f.trips.vehicle("B 1 LD", "100"), f.trips.driver("BUDI"))
	f.carrier = f.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) VALUES($1,'JNE','JNE',$2,$2) RETURNING id`, f.company, f.staff())
	f.arrive(f.from, f.milk, "SOON", 5, 10, 100)
	f.arrive(f.from, f.bolts, "", 0, 20, 10)
	f.exec(`UPDATE products SET weight_kg=2,volume_cbm=0.25 WHERE id=$1`, f.milk)
	return f
}

func loadAt(load int64) string { return fmt.Sprintf("/distribution/loads/%d", load) }

// sold is the label of a confirmed delivery order.
func (f *loadSuite) sold(customer int64, quantity int, product int64) string {
	f.t.Helper()
	return "DELIVERY " + f.text(`SELECT doc_number FROM delivery_orders WHERE id=$1`, f.ordered(f.seller, f.company, customer, f.from, quantity, product))
}

// moved is the label of an approved transfer.
func (f *loadSuite) moved(goods ...string) string {
	f.t.Helper()
	return "TRANSFER " + f.text(`SELECT transfer_number FROM transfer_orders WHERE id=$1`, f.approved(goods...))
}

func (f *loadSuite) fetch(who, path string) string {
	f.t.Helper()
	page := f.people[who].do(http.MethodGet, path, nil, nil)
	require.Equal(f.t, http.StatusOK, page.Code, path)
	return page.Body.String()
}

// load puts documents together on the page of what waits.
func (f *loadSuite) load(documents ...string) int64 {
	f.t.Helper()
	page := f.fetch("loader", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d", f.from))
	form, found := formTo(f.t, page, "/distribution/loads")
	require.True(f.t, found)
	for _, document := range documents {
		require.Contains(f.t, page, `value="`+document+`"`)
	}
	form["document"] = documents
	form.Del("step")
	_, said := f.people["loader"].tell("/distribution/loads", form)
	require.Contains(f.t, messages(said), "The load was made")
	return f.id(`SELECT MAX(id) FROM loads WHERE company_id=$1`, f.company)
}

// does presses a button of the page of a load and returns what the next page says.
func (f *loadSuite) does(who string, load int64, step string, change ...string) string {
	f.t.Helper()
	return messages(f.trips.fill(who, loadAt(load), loadAt(load)+"/"+step, change...))
}

// onTrip lets the load go with the trip of the suite.
func (f *loadSuite) onTrip(load int64) {
	f.t.Helper()
	require.Contains(f.t, f.does("planner", load, "trip", "trip_id", fmt.Sprint(f.trip)), "goes with this trip")
}

// part is the step of a document of a load.
func (f *loadSuite) part(load int64, label, step string) string {
	_, number, _ := strings.Cut(label, " ")
	return fmt.Sprintf("documents/%d/%s", f.id(`SELECT id FROM v_load_documents WHERE load_id=$1 AND number=$2`, load, number), step)
}

// how is the state of a load and of what is on it, by its stops.
func (f *loadSuite) how(load int64) string {
	return f.text(`SELECT v.state||':'||COALESCE((SELECT ' '||STRING_AGG(d.kind||' '||d.state,', ' ORDER BY d.stop,d.id) FROM v_load_documents d WHERE d.load_id=v.id),'') FROM v_loads v WHERE v.id=$1`, load)
}

// everythingNow is all that a refused step may not change.
func (f *loadSuite) everythingNow() string {
	return f.text(`SELECT CONCAT_WS(' | ',(SELECT STRING_AGG(l::text,' ' ORDER BY id) FROM loads l WHERE company_id=$1),(SELECT STRING_AGG(d::text,' ' ORDER BY id) FROM load_documents d WHERE company_id=$1),(SELECT STRING_AGG(o.id||o.status::text||o.updated_at,' ' ORDER BY id) FROM delivery_orders o WHERE company_id=$1),
		(SELECT STRING_AGG(o::text,' ' ORDER BY id) FROM transfer_orders o WHERE company_id=$1),(SELECT STRING_AGG(b.warehouse_id||' '||b.product_id||' '||b.qty,' ' ORDER BY b.warehouse_id,b.product_id) FROM inventory_balances b JOIN warehouses w ON w.id=b.warehouse_id JOIN branches c ON c.id=w.branch_id WHERE c.company_id=$1),
		(SELECT COUNT(*)::text FROM journal_entries WHERE company_id=$1),(SELECT STRING_AGG(r::text,' ' ORDER BY id) FROM planning_rules r WHERE company_id=$1),(SELECT STRING_AGG(p::text,' ' ORDER BY id) FROM delivery_places p WHERE company_id=$1))`, f.company)
}

// TestALoadFromWhatWaitsToItsLastStop: deliveries and a transfer of one warehouse go with one vehicle, their goods leave
// the stock and the ledger with their own documents, and the load is complete with the last one, wherever that is said.
func TestALoadFromWhatWaitsToItsLastStop(t *testing.T) {
	f := newLoadSuite(t)
	first, second, third := f.sold(f.shop, 2, f.milk), f.moved("MILK", "3", "BOLT", "5"), f.sold(f.stall, 1, f.bolts)
	also := f.sold(f.shop, 1, f.milk)
	f.agreesWith("890 0 310") // the goods of deliveries have left the books when they were confirmed

	page := f.fetch("loader", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d", f.from))
	require.Contains(t, page, "Jl. Melati 1, Bogor, 16111")
	unit := func(product int64) string {
		return f.text(`SELECT p.name||' × %s '||u.code FROM products p JOIN units u ON u.id=p.unit_id WHERE p.id=$1`, product)
	}
	require.Contains(t, page, fmt.Sprintf(unit(f.milk), "2"))
	require.Contains(t, page, fmt.Sprintf(unit(f.milk), "3")+", "+fmt.Sprintf(unit(f.bolts), "5"), "goods of a transfer")
	require.Contains(t, page, "not known", "bolts have no weight")
	require.Contains(t, page, "or more", "the transfer has milk and bolts")
	require.NotContains(t, f.fetch("loader", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d&q=melati", f.from)), third)
	form, _ := formTo(t, page, "/distribution/loads")
	form["document"], form["step"] = []string{first, second}, []string{"add_up"}
	summed := f.people["loader"].do(http.MethodPost, "/distribution/loads", form, nil).Body.String()
	require.Contains(t, summed, "<dd>2</dd>")
	require.Contains(t, summed, "<span>10</span>", "five units of two kilos")
	require.Equal(t, 2, strings.Count(summed, " checked>"))
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM loads WHERE company_id=$1`, f.company), "nothing was made yet")

	load := f.load(first, second, third)
	require.Regexp(t, `^LD-\d{4}-\d{5}$`, f.text(`SELECT load_number FROM loads WHERE id=$1`, load))
	require.Equal(t, "10.0000", f.text(`SELECT total_weight_kg::text FROM loads WHERE id=$1`, load))
	require.NotContains(t, f.fetch("loader", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d", f.from)), first, "it is on a load")
	page = f.fetch("loader", loadAt(load))
	require.NotContains(t, page, loadAt(load)+"/dispatch")
	form, _ = formTo(t, page, loadAt(load)+"/documents")
	form["document"] = []string{also}
	_, said := f.people["loader"].tell(loadAt(load)+"/documents", form)
	require.Contains(t, messages(said), "The load has grown")
	stops := func() string {
		return f.text(`SELECT STRING_AGG(d.stop||' '||SPLIT_PART(d.number,'-',1),', ' ORDER BY d.stop,d.id) FROM v_load_documents d WHERE d.load_id=$1`, load)
	}
	require.Equal(t, "1 DO, 1 DO, 2 TO, 3 DO", stops(), "two for the same shop are one stop")
	require.Contains(t, f.does("loader", load, f.part(load, third, "earlier")), "The order was changed")
	require.Equal(t, "1 DO, 1 DO, 2 DO, 3 TO", stops())
	require.Contains(t, f.does("loader", load, f.part(load, also, "remove")), "Taken off the load")
	f.onTrip(load)
	require.Contains(t, f.fetch("dispatcher", loadAt(load)), "The vehicle B 1 LD carries 10 kg, at most 100 kg")
	require.Contains(t, f.fetch("planner", tripPage(f.trip)), f.text(`SELECT load_number FROM loads WHERE id=$1`, load))

	require.Contains(t, f.does("dispatcher", load, "dispatch"), "The load has left")
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY IN_TRANSIT, TRANSFER IN_TRANSIT", f.how(load))
	require.Equal(t, "B 1 LD BUDI", f.text(`SELECT DISTINCT vehicle_number||' '||driver_name FROM delivery_orders WHERE company_id=$1 AND status='IN_TRANSIT'`, f.company))
	require.Equal(t, f.text(`SELECT vehicle_id||' '||driver_id FROM trips WHERE id=$1`, f.trip), f.text(`SELECT vehicle_id||' '||driver_id FROM transfer_orders WHERE company_id=$1`, f.company))
	f.agreesWith("540 350 310")
	require.Equal(t, "4@100 SOON 4 5", f.here(f.from, f.milk), "what was sold left the books before, and does not leave twice")

	// The deliverer cannot say that the transfer is there, and the storekeeper nothing about deliveries.
	require.NotContains(t, f.fetch("deliverer", loadAt(load)), f.part(load, second, "arrive"))
	require.NotContains(t, f.fetch("storekeeper", loadAt(load)), f.part(load, first, "arrive"))
	require.Contains(t, f.does("deliverer", load, f.part(load, first, "arrive"), "at", time.Now().AddDate(0, 0, 1).Format("2006-01-02T15:04")), "still to come")
	require.Contains(t, f.does("deliverer", load, f.part(load, first, "arrive")), "The arrival was recorded")
	require.Contains(t, f.does("storekeeper", load, f.part(load, second, "arrive")), "The arrival was recorded")
	require.Equal(t, "IN_TRANSIT: DELIVERY ARRIVED, DELIVERY IN_TRANSIT, TRANSFER ARRIVED", f.how(load))
	require.Equal(t, "3@100 SOON 3 5", f.here(f.to, f.milk))
	f.agreesWith("890 0 310")
	f.seller.tell(fmt.Sprintf("/delivery/orders/%d/complete", f.id(`SELECT id FROM delivery_orders WHERE 'DELIVERY '||doc_number=$1 AND company_id=$2`, third, f.company)), url.Values{"delivered_at": {time.Now().Format(time.DateOnly)}})
	require.Equal(t, "DELIVERED: DELIVERY ARRIVED, DELIVERY ARRIVED, TRANSFER ARRIVED", f.how(load), "it was the last one, on its own page")
	page = f.fetch("watcher", loadAt(load))
	require.Contains(t, page, "Complete")
	require.Contains(t, page, "Left")
	require.NotContains(t, page, "/arrive")
	list := f.fetch("watcher", "/distribution/loads?status=DELIVERED&q=warung")
	require.Contains(t, list, loadAt(load))
	require.NotContains(t, f.fetch("watcher", "/distribution/loads?status=IN_TRANSIT"), loadAt(load))
}

func tripPage(trip int64) string { return tripAt(trip) }

// agreesWith compares the accounts of the stock, of goods on their way and of what was sold, and the first two with the
// goods themselves.
func (f *loadSuite) agreesWith(ledger string) {
	f.t.Helper()
	require.Equal(f.t, ledger, f.ledger())
	f.agrees()
}

// TestTheOrderOfStopsIsSuggested: from coordinates when all are known, otherwise from postcodes and cities, and people
// change it. The page says what it is based on.
func TestTheOrderOfStopsIsSuggested(t *testing.T) {
	f := newLoadSuite(t)
	f.exec(`UPDATE warehouses SET address='Jl. Pabrik 5, Bogor 16110' WHERE id=$1`, f.from)
	far := f.id(`INSERT INTO customers(code,name,company_id,city,postal_code,created_by) VALUES($1,'Jauh',$2,'Surabaya','60111',$3) RETURNING id`, "K3"+f.suffix, f.company, f.staff())
	load := f.load(f.sold(far, 1, f.bolts), f.sold(f.stall, 1, f.bolts), f.sold(f.shop, 1, f.milk))
	stops := func() string {
		return f.text(`SELECT l.route_basis||': '||STRING_AGG(c.name,', ' ORDER BY d.stop) FROM loads l JOIN load_documents d ON d.load_id=l.id JOIN delivery_orders o ON o.id=d.delivery_order_id JOIN customers c ON c.id=o.customer_id WHERE l.id=$1 GROUP BY l.id`, load)
	}
	require.Equal(t, ": Jauh, Warung Dua, Toko Satu", stops())
	require.Contains(t, f.fetch("router", loadAt(load)), "Not arranged yet")
	require.NotContains(t, f.fetch("loader", loadAt(load)), loadAt(load)+"/suggest")
	require.Contains(t, f.does("router", load, "suggest"), "An order was suggested")
	require.Equal(t, "AREA: Toko Satu, Jauh, Warung Dua", stops(), "16111 is next to 16110; of the others nothing says more")
	require.Contains(t, f.fetch("router", loadAt(load)), "from postcodes and cities")

	// Coordinates of all of them change the order. A wrong one is refused with the name of the place.
	where := url.Values{"place": {fmt.Sprint("W", f.from), fmt.Sprint("C", f.shop), fmt.Sprint("C", f.stall), fmt.Sprint("C", far)}, "coordinates": {"-6.60, 106.80", "-7.30, 108.20", "-6.24, 107.00", "-7.26, 112.75"}}
	say := func(change ...string) string {
		form := url.Values{"place": where["place"], "coordinates": slices.Clone(where["coordinates"])}
		for i, value := range change {
			form["coordinates"][i] = value
		}
		_, said := f.people["loader"].tell(loadAt(load)+"/places", form)
		return messages(said)
	}
	require.Contains(t, say("-6.60, 106.80", "Bogor"), "Toko Satu: Write coordinates as a map gives them")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM delivery_places WHERE company_id=$1`, f.company), "nor the others")
	require.Contains(t, say(), "The coordinates were saved")
	require.Contains(t, f.fetch("loader", loadAt(load)), `value="-6.6, 106.8"`)
	f.does("router", load, "suggest")
	require.Equal(t, "COORDINATES: Warung Dua, Toko Satu, Jauh", stops())
	require.Contains(t, f.fetch("router", loadAt(load)), "It need not be the shortest way")
	f.does("loader", load, fmt.Sprintf("documents/%d/earlier", f.id(`SELECT MAX(id) FROM load_documents WHERE load_id=$1 AND stop=3`, load)))
	require.Equal(t, "HAND: Warung Dua, Jauh, Toko Satu", stops())
	say("", "", "", "")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM delivery_places WHERE company_id=$1`, f.company))
	// A place that is not of this load is not touched, whoever sends its key.
	stranger := f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'Other',$2,$3) RETURNING id`, "K4"+f.suffix, f.company, f.staff())
	f.people["loader"].tell(loadAt(load)+"/places", url.Values{"place": {fmt.Sprint("C", stranger)}, "coordinates": {"1, 1"}})
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM delivery_places`))

	// Without anything to go by the program says so and changes nothing.
	f.exec(`UPDATE customers SET city=NULL,postal_code=NULL WHERE company_id=$1`, f.company)
	require.Contains(t, f.does("router", load, "suggest"), "Nothing is known about where these stops are")
	require.Equal(t, "HAND: Warung Dua, Jauh, Toko Satu", stops())
}

// TestTheBillOfALoad: what a carrier asks for a load of transfers becomes part of the cost of their goods, and what it asks
// for deliveries is an expense. Every page that belongs together leads to the others.
func TestTheBillOfALoad(t *testing.T) {
	f := newLoadSuite(t)
	accrued := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,'LIABILITY') RETURNING id`, "OWED"+f.suffix[8:])
	for key, account := range map[string]int64{"accrued": accrued, "difference": f.loss, "expense": f.loss} {
		f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('FREIGHT',$1,$2,$3)`, "freight."+key, account, f.company)
	}
	f.exec(`UPDATE carriers SET supplier_id=(SELECT MIN(id) FROM suppliers WHERE company_id=$1) WHERE id=$2`, f.company, f.carrier)
	_, all := f.everything("boss", f.company)
	sent := func(documents ...string) int64 {
		load := f.load(documents...)
		f.does("loader", load, "carrier", "carrier_id", fmt.Sprint(f.carrier))
		require.NotContains(t, f.fetch("payer", loadAt(load)), "Enter the bill of the carrier", "it has not left")
		require.Contains(t, f.does("dispatcher", load, "dispatch"), "The load has left")
		return load
	}
	bill := func(load int64, change ...string) (string, int64) {
		page := f.fetch("payer", loadAt(load))
		_, link, found := strings.Cut(page, `<a href="/logistics/freight/new?`)
		require.True(t, found)
		link, _, _ = strings.Cut(link, `"`)
		shown := f.people["payer"].do(http.MethodGet, "/logistics/freight/new?"+strings.ReplaceAll(link, "&amp;", "&"), nil, nil).Body.String()
		form, _ := formTo(t, shown, "/logistics/freight/new")
		require.Equal(t, []string{"LOAD " + f.text(`SELECT load_number FROM loads WHERE id=$1`, load)}, form["goods"])
		form.Set("amount", "120")
		for i := 0; i < len(change); i += 2 {
			form.Set(change[i], change[i+1])
		}
		_, said := f.people["payer"].tell("/logistics/freight/new", form)
		return messages(said), f.id(`SELECT COALESCE(MAX(id),0) FROM freight_charges WHERE company_id=$1`, f.company)
	}
	moved := f.moved("MILK", "4")
	load := sent(moved)
	_, charge := bill(load, "basis", "QUANTITY")
	require.Equal(t, "GOODS", f.text(`SELECT purpose FROM freight_charges WHERE id=$1 AND load_id=$2`, charge, load))
	post := func(charge int64) string {
		_, said := all.tell(fmt.Sprintf("/logistics/freight/%d/post", charge), nil)
		return messages(said)
	}
	require.Contains(t, post(charge), "have not arrived yet")
	f.does("storekeeper", load, f.part(load, moved, "arrive"))
	require.NotContains(t, post(charge), "have not arrived yet")
	require.Equal(t, "4@130 SOON 4 5", f.here(f.to, f.milk), "four at 100, and 30 of the freight each")

	// Deliveries are sold: nothing in stock takes a part of the bill.
	sold := f.sold(f.shop, 2, f.milk)
	mixed := sent(sold, f.moved("BOLT", "1"))
	said, last := bill(mixed, "purpose", "GOODS")
	require.Contains(t, said, "This load took deliveries to customers, too")
	require.Equal(t, charge, last)
	_, expense := bill(mixed)
	require.Greater(t, expense, charge)
	require.Equal(t, "EXPENSE", f.text(`SELECT purpose FROM freight_charges WHERE id=$1`, expense))
	post(expense)
	require.Equal(t, "POSTED", f.text(`SELECT status FROM freight_charges WHERE id=$1`, expense))
	require.Equal(t, "4@130 SOON 4 5", f.here(f.to, f.milk))

	delivery := f.id(`SELECT delivery_order_id FROM load_documents WHERE load_id=$1 AND delivery_order_id IS NOT NULL`, mixed)
	transfer := f.id(`SELECT transfer_order_id FROM load_documents WHERE load_id=$1`, load)
	onRoad := f.load(f.sold(f.stall, 1, f.bolts))
	f.onTrip(onRoad)
	riding := f.id(`SELECT delivery_order_id FROM load_documents WHERE load_id=$1`, onRoad)
	link := func(from, to string) {
		t.Helper()
		require.Contains(t, all.do(http.MethodGet, from, nil, nil).Body.String(), `href="`+to+`"`, "from %s", from)
	}
	for from, to := range map[string]string{
		loadAt(load): fmt.Sprintf("/logistics/freight/%d", charge), fmt.Sprintf("/logistics/freight/%d", charge): loadAt(load), loadAt(mixed): fmt.Sprintf("/delivery/orders/%d", delivery),
		fmt.Sprintf("/delivery/orders/%d", delivery): loadAt(mixed), transferPath(transfer): loadAt(load), tripAt(f.trip): loadAt(onRoad), loadAt(onRoad): tripAt(f.trip),
		fmt.Sprintf("/delivery/orders/%d", riding): tripAt(f.trip), fmt.Sprintf("/logistics/carriers/%d", f.carrier): loadAt(load),
	} {
		link(from, to)
	}
	link(loadAt(load), transferPath(transfer))
	// Who may not open a load reads its number.
	f.user("driver", f.company, shared.PermDeliveryOrderView)
	page := f.signIn("driver").do(http.MethodGet, fmt.Sprintf("/delivery/orders/%d", delivery), nil, nil).Body.String()
	require.NotContains(t, page, loadAt(mixed))
	require.Contains(t, page, f.text(`SELECT load_number FROM loads WHERE id=$1`, mixed))
}

// TestALoadThatCannotLeaveStaysAsItIs: whatever hinders one document is said, and nothing of the others has happened.
func TestALoadThatCannotLeaveStaysAsItIs(t *testing.T) {
	f := newLoadSuite(t)
	sold, second, moved := f.sold(f.shop, 2, f.milk), f.sold(f.stall, 1, f.bolts), f.moved("BOLT", "5", "MILK", "4")
	load := f.load(sold, second, moved)
	number := func(label string) string { _, n, _ := strings.Cut(label, " "); return n }
	send := func(who string) string {
		_, said := f.people[who].tell(loadAt(load)+"/dispatch", nil)
		return messages(said)
	}
	stays := func(who, why string) {
		t.Helper()
		before := f.everythingNow()
		require.Contains(t, send(who), why)
		require.Equal(t, before, f.everythingNow(), why)
	}
	stays("dispatcher", "Choose its trip or its carrier first")
	// A carrier that nobody knows, or a service that none has, leaves nothing behind.
	before := f.everythingNow()
	_, said := f.people["loader"].tell(loadAt(load)+"/carrier", url.Values{"carrier_id": {fmt.Sprint(f.carrier)}, "service": {"EXPRES"}})
	require.NotContains(t, messages(said), "The carrier was saved")
	_, said = f.people["loader"].tell(loadAt(load)+"/carrier", url.Values{"carrier_id": {"987654321"}, "service": {"EXPRESS"}})
	require.NotContains(t, messages(said), "The carrier was saved")
	require.Equal(t, before, f.everythingNow())
	f.onTrip(load)
	stays("half", number(moved)+": Your rights do not cover this document")

	f.exec(`UPDATE inventory_balances SET qty=3 WHERE warehouse_id=$1 AND product_id=$2`, f.from, f.milk)
	stays("dispatcher", number(moved)+": MILK"+f.suffix+": there are only 3 in")
	f.exec(`UPDATE inventory_balances SET qty=8 WHERE warehouse_id=$1 AND product_id=$2`, f.from, f.milk)
	hold := f.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,warehouse_id,reason,status,created_by) VALUES($1,'MANUAL',1,$2,$3,'rust','ACTIVE',$4) RETURNING id`, f.company, f.bolts, f.from, f.staff())
	stays("dispatcher", "rust")
	f.exec(`UPDATE qms_holds SET status='RELEASED' WHERE id=$1`, hold)

	f.exec(`UPDATE products SET weight_kg=40 WHERE id=$1`, f.milk)
	stays("dispatcher", "The vehicle B 1 LD carries 240 kg, at most 100 kg")
	f.exec(`UPDATE products SET weight_kg=2 WHERE id=$1`, f.milk)

	// Somebody cancels the transfer: the load leaves without it, once it was taken off.
	f.step("creator", f.id(`SELECT id FROM transfer_orders WHERE company_id=$1`, f.company), "cancel", url.Values{"reason": {"no"}})
	stays("dispatcher", number(moved)+": does not wait to be sent any more")
	f.does("loader", load, f.part(load, moved, "remove"))

	// A rule holds the load back, and one that only warns does not. Whoever sees the load sees both.
	rule := func(change ...string) string {
		return messages(f.trips.fill("ruler", "/distribution/planning/rules", "/distribution/planning/rules", append([]string{"warehouse_id", fmt.Sprint(f.from)}, change...)...))
	}
	require.Contains(t, rule("name", "Kecil", "kind", "ITEMS", "limit", "2.5"), "without decimals")
	require.Contains(t, rule("name", "Kecil", "kind", "ITEMS", "limit", "2"), "The rule was made")
	require.Contains(t, rule("name", "Ringan", "kind", "WEIGHT", "limit", "3.5", "effect", "WARN"), "The rule was made")
	stays("dispatcher", "Rule &#34;Kecil&#34;: The quantity is 3, at most 2")
	page := f.fetch("watcher", loadAt(load))
	require.Contains(t, page, "The weight is 4 kg, at most 3,5 kg")
	require.Contains(t, page, "Cannot leave")
	require.Contains(t, page, "Take note")
	off := func(name string) {
		t.Helper()
		path := fmt.Sprintf("/distribution/planning/rules/%d/active", f.id(`SELECT id FROM planning_rules WHERE company_id=$1 AND rule_name=$2`, f.company, name))
		require.Contains(t, messages(f.trips.fill("ruler", "/distribution/planning/rules", path)), "switched off")
	}
	off("Kecil")
	soon, later := time.Now().In(shared.BusinessLocation).Add(time.Hour).Format("15:04"), time.Now().In(shared.BusinessLocation).Add(2*time.Hour).Format("15:04")
	require.Contains(t, rule("name", "Jam", "kind", "TIME_WINDOW", "from", soon, "until", later), "The rule was made")
	stays("dispatcher", "Leaves between "+soon+" and "+later)
	off("Jam")
	require.Contains(t, rule("name", "Van saja", "kind", "VEHICLE_TYPE", "vehicle_type", "VAN"), "The rule was made")
	stays("dispatcher", "An own vehicle has to be a van")
	off("Van saja")
	// One with an expression of an earlier release holds loads back until somebody switches it off, and says so.
	f.exec(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,custom_rule_expression,created_by) VALUES($1,$2,'Lama','CUSTOM','a>b',$3)`, f.company, f.from, f.staff())
	stays("dispatcher", "The program cannot check this rule")
	require.Contains(t, f.fetch("ruler", "/distribution/planning/rules"), "a&gt;b")
	off("Lama")
	require.Equal(t, http.StatusNotFound, f.people["ruler"].do(http.MethodPost, "/distribution/planning/rules/987654321/active", url.Values{"active": {"false"}}, nil).Code)
	require.Contains(t, send("dispatcher"), "The load has left")
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY IN_TRANSIT", f.how(load))
	stays("dispatcher", "This load has moved on")
}

// TestALoadLeavesOnce: whoever presses the button, how often and with whom, the goods leave once.
func TestALoadLeavesOnce(t *testing.T) {
	f := newLoadSuite(t)
	var loads []int64
	for range 4 {
		loads = append(loads, f.load(f.moved("MILK", "1", "BOLT", "2"), f.moved("BOLT", "1", "MILK", "1"), f.sold(f.shop, 1, f.bolts)))
	}
	for _, load := range loads {
		f.does("loader", load, "carrier", "carrier_id", fmt.Sprint(f.carrier), "service", "EXPRESS", "tracking_number", "R-1")
	}
	// The same page twice.
	form, _ := formTo(t, f.fetch("dispatcher", loadAt(loads[0])), loadAt(loads[0])+"/dispatch")
	_, said := f.people["dispatcher"].tell(loadAt(loads[0])+"/dispatch", form)
	require.Contains(t, messages(said), "The load has left")
	_, said = f.people["dispatcher"].tell(loadAt(loads[0])+"/dispatch", form)
	require.Contains(t, messages(said), shared.UserMessage(shared.ErrSentTwice)[:10])
	require.Equal(t, "JNE R-1", f.text(`SELECT DISTINCT c.carrier_name||' '||o.tracking_number FROM transfer_orders t JOIN carriers c ON c.id=t.carrier_id,delivery_orders o WHERE t.company_id=$1 AND o.company_id=$1 AND o.status='IN_TRANSIT'`, f.company))

	// Several people at once, each load by two of them, while others send the same documents by themselves.
	var wg sync.WaitGroup
	for _, load := range loads[1:] {
		for range 2 {
			c := f.signIn("dispatcher")
			wg.Go(func() { c.tell(loadAt(load)+"/dispatch", nil) })
		}
		transfer := f.id(`SELECT MAX(transfer_order_id) FROM load_documents WHERE load_id=$1`, load)
		c := f.signIn("sender")
		form, _ := formTo(t, f.people["sender"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), transferPath(transfer)+"/dispatch")
		wg.Go(func() { c.tell(transferPath(transfer)+"/dispatch", form) })
	}
	wg.Wait()
	// Each transfer left once: with its load, or by itself, and then the load stayed.
	sent := f.id(`SELECT COUNT(*) FROM transfer_orders WHERE company_id=$1 AND status='IN_TRANSIT'`, f.company)
	require.EqualValues(t, sent*2, f.id(`SELECT COUNT(*) FROM inventory_tx WHERE company_id=$1 AND code LIKE 'TO-%-OUT'`, f.company))
	for _, load := range loads {
		how := f.how(load)
		switch {
		case strings.HasPrefix(how, "IN_TRANSIT"):
			require.Equal(t, "IN_TRANSIT: TRANSFER IN_TRANSIT, TRANSFER IN_TRANSIT, DELIVERY IN_TRANSIT", how)
		default:
			require.Equal(t, "PLANNED: TRANSFER WAITING, TRANSFER IN_TRANSIT, DELIVERY WAITING", how, "the second transfer was sent by itself")
		}
	}
	f.agrees()
}

// TestLoadsWithTheSameGoodsLeaveAtTheSameMoment: two loads need the same stock in opposite order, and neither waits for the
// other for ever.
func TestLoadsWithTheSameGoodsLeaveAtTheSameMoment(t *testing.T) {
	f := newLoadSuite(t)
	loads := []int64{f.load(f.moved("MILK", "1"), f.moved("BOLT", "1")), f.load(f.moved("BOLT", "1"), f.moved("MILK", "1"))}
	var sends []func()
	said := make([]string, len(loads))
	for i, load := range loads {
		f.does("loader", load, "carrier", "carrier_id", fmt.Sprint(f.carrier))
		c := f.signIn("dispatcher")
		sends = append(sends, func() { _, said[i] = c.tell(loadAt(load)+"/dispatch", nil) })
	}
	f.queue(`SELECT 1 FROM inventory_balances WHERE product_id=$1 FOR UPDATE`, f.milk, sends...)
	for i, load := range loads {
		require.Contains(t, messages(said[i]), "The load has left")
		require.Equal(t, "IN_TRANSIT: TRANSFER IN_TRANSIT, TRANSFER IN_TRANSIT", f.how(load))
	}
	f.agrees()
}

// TestWhatDidNotGetThere: a stop that failed leaves the load open and says what to do; goods come back with their documents.
func TestWhatDidNotGetThere(t *testing.T) {
	f := newLoadSuite(t)
	sold, second, moved := f.sold(f.shop, 2, f.milk), f.sold(f.stall, 1, f.bolts), f.moved("MILK", "4")
	load := f.load(sold, second, moved)
	f.onTrip(load)
	f.does("dispatcher", load, "dispatch")
	fail := func(who, label string, change ...string) string {
		t.Helper()
		path := f.part(load, label, "fail")
		form, found := formTo(t, f.fetch(who, loadAt(load)), loadAt(load)+"/"+path)
		require.True(t, found, "%s may not say that about %s", who, label)
		form.Del("back")
		for i := 0; i < len(change); i += 2 {
			form.Set(change[i], change[i+1])
		}
		_, said := f.people[who].tell(loadAt(load)+"/"+path, form)
		return messages(said)
	}
	require.Contains(t, fail("dispatcher", sold), "Give a reason")
	require.Contains(t, fail("dispatcher", sold, "reason", "nobody was there"), "Recorded")
	require.Contains(t, f.fetch("watcher", loadAt(load)), "nobody was there")
	require.Contains(t, f.fetch("watcher", "/distribution/loads?status=FAILED"), loadAt(load))
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY IN_TRANSIT, TRANSFER IN_TRANSIT", f.how(load))
	f.agreesWith("590 400 210")

	// The trip ends with goods on board. The page says so, and another trip or a carrier takes them.
	f.trips.step("planner", f.trip, "start")
	f.trips.step("planner", f.trip, "finish")
	require.Contains(t, f.fetch("watcher", loadAt(load)), "Its trip is over")
	f.does("dispatcher", load, "carrier", "carrier_id", fmt.Sprint(f.carrier))
	require.NotContains(t, f.fetch("watcher", loadAt(load)), "Its trip is over")

	// The dispatcher sends deliveries, so they may take one back; it waits for another load. The transfer is not theirs.
	require.Contains(t, fail("dispatcher", second, "reason", "refused", "back", "true"), "Recorded")
	require.Contains(t, fail("dispatcher", moved, "reason", "x", "back", "true"), "Your rights do not cover this document")
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY BACK, TRANSFER IN_TRANSIT", f.how(load))
	next := f.load(second)
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY BACK, TRANSFER IN_TRANSIT", f.how(load), "also when it goes with another one")
	require.Contains(t, fail("storekeeper", moved, "reason", "flood", "back", "true"), "Recorded")
	require.Equal(t, "CANCELLED", f.text(`SELECT status FROM transfer_orders WHERE company_id=$1`, f.company))
	require.Equal(t, "8@100 SOON 8 5", f.here(f.from, f.milk))
	f.agreesWith("990 0 210")
	require.Contains(t, f.does("deliverer", load, f.part(load, sold, "arrive")), "The arrival was recorded")
	require.Equal(t, "DELIVERED: DELIVERY ARRIVED, DELIVERY BACK, TRANSFER BACK", f.how(load))

	// When all of it comes back, nothing was delivered.
	f.does("loader", next, "carrier", "carrier_id", fmt.Sprint(f.carrier))
	f.does("dispatcher", next, "dispatch")
	load = next
	fail("dispatcher", second, "reason", "again", "back", "true")
	require.Equal(t, "CANCELLED: DELIVERY BACK", f.how(next))
	require.Equal(t, "CONFIRMED", f.text(`SELECT status::text FROM delivery_orders WHERE 'DELIVERY '||doc_number=$1 AND company_id=$2`, second, f.company))
}

// TestALoadIsRecordedAfterItsTrip: the vehicle is back before somebody says that its load has left.
func TestALoadIsRecordedAfterItsTrip(t *testing.T) {
	f := newLoadSuite(t)
	sold, second := f.sold(f.shop, 2, f.milk), f.sold(f.stall, 1, f.bolts)
	load := f.load(sold, second)
	f.onTrip(load)
	f.trips.step("planner", f.trip, "start")
	f.trips.step("planner", f.trip, "finish")
	// It can still go with a carrier, if the vehicle has left it behind.
	_, found := formTo(t, f.fetch("dispatcher", loadAt(load)), loadAt(load)+"/carrier")
	require.True(t, found)
	require.Contains(t, f.does("dispatcher", load, "dispatch"), "The load has left")
	require.Equal(t, "B 1 LD BUDI", f.text(`SELECT DISTINCT vehicle_number||' '||driver_name FROM delivery_orders WHERE company_id=$1`, f.company))
	before := time.Now().Add(-time.Hour).In(shared.BusinessLocation).Format("2006-01-02T15:04")
	f.exec(`UPDATE delivery_orders SET created_at=created_at-INTERVAL '1 day',confirmed_at=confirmed_at-INTERVAL '1 day' WHERE company_id=$1`, f.company)
	require.Contains(t, f.does("deliverer", load, f.part(load, sold, "arrive"), "at", before), "That is before the load left")
	require.Contains(t, f.does("deliverer", load, f.part(load, sold, "arrive")), "The arrival was recorded")
	require.Contains(t, f.fetch("watcher", loadAt(load)), "Its trip is over", "the other one needs another way")
	f.does("deliverer", load, f.part(load, second, "arrive"))
	require.Equal(t, "DELIVERED: DELIVERY ARRIVED, DELIVERY ARRIVED", f.how(load))
}

// TestACancelledLoadFreesWhatWasOnIt: its documents wait again, and its trip does not carry it any more.
func TestACancelledLoadFreesWhatWasOnIt(t *testing.T) {
	f := newLoadSuite(t)
	sold, moved := f.sold(f.shop, 2, f.milk), f.moved("BOLT", "4")
	load := f.load(sold, moved)
	f.onTrip(load)
	// What is on a load is on no other, and goes with no trip by itself.
	_, said := f.people["loader"].tell("/distribution/loads", url.Values{"warehouse_id": {fmt.Sprint(f.from)}, "document": {sold}})
	require.Contains(t, messages(said), "already")
	require.Contains(t, f.trips.add(f.trip, sold), "choose that load")
	require.Contains(t, f.does("dispatcher", load, "cancel", "reason", "rain"), "waits again")
	require.Equal(t, "CANCELLED", f.how(load)[:9])
	require.Empty(t, f.trips.stops(f.trip))
	require.Contains(t, f.fetch("planner", tripPage(f.trip)), "/distribution") // the menu; the trip itself is empty
	require.Equal(t, "CONFIRMED APPROVED", f.text(`SELECT (SELECT status::text FROM delivery_orders WHERE company_id=$1)||' '||(SELECT status FROM transfer_orders WHERE company_id=$1)`, f.company))

	// Alone on a trip, it is on no load.
	require.Contains(t, f.trips.add(f.trip, moved), "The stop was added")
	page := f.fetch("loader", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d", f.from))
	require.Contains(t, page, "Goes with a trip by itself")
	_, said = f.people["loader"].tell("/distribution/loads", url.Values{"warehouse_id": {fmt.Sprint(f.from)}, "document": {moved}})
	require.Contains(t, messages(said), "by itself; take it off there first")
	require.NotZero(t, f.load(sold))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM loads WHERE company_id=$1`, f.company), "the refused ones left nothing")

	// Two people take the same document at the same moment.
	third := f.sold(f.stall, 1, f.milk)
	var wg sync.WaitGroup
	for range 4 {
		c := f.signIn("loader")
		wg.Go(func() {
			c.tell("/distribution/loads", url.Values{"warehouse_id": {fmt.Sprint(f.from)}, "document": {third}})
		})
	}
	planner := f.signIn("planner")
	wg.Go(func() { planner.tell(tripAt(f.trip)+"/stops", url.Values{"document": {third}, "once": {"t"}}) })
	wg.Wait()
	require.EqualValues(t, 1, f.id(`SELECT (SELECT COUNT(*) FROM load_documents d JOIN delivery_orders o ON o.id=d.delivery_order_id WHERE d.active AND 'DELIVERY '||o.doc_number=$1 AND o.company_id=$2)+(SELECT COUNT(*) FROM trip_stops p JOIN delivery_orders o ON o.id=p.delivery_order_id WHERE 'DELIVERY '||o.doc_number=$1 AND o.company_id=$2)`, third, f.company))
}

// TestEveryStepOfALoadHasItsOwnRight: who may only look finds no button and is refused, and nobody finds a load of another
// company.
func TestEveryStepOfALoadHasItsOwnRight(t *testing.T) {
	f := newLoadSuite(t)
	sold, moved := f.sold(f.shop, 2, f.milk), f.moved("BOLT", "4")
	planned, sent := f.load(sold), f.load(moved)
	f.does("loader", sent, "carrier", "carrier_id", fmt.Sprint(f.carrier))
	f.does("dispatcher", sent, "dispatch")
	f.exec(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,max_items_per_load,created_by) VALUES($1,$2,'R','CAPACITY',500,$3)`, f.company, f.from, f.staff())
	rule := f.id(`SELECT id FROM planning_rules WHERE company_id=$1`, f.company)
	other, _, _ := f.httpSuite.company("B")
	_, stranger := f.everything("stranger", other)
	f.user("nobody", f.company, shared.PermInventoryView)
	f.people["nobody"], f.people["stranger"] = f.signIn("nobody"), stranger

	form := url.Values{"reason": {"x"}, "document": {sold}, "carrier_id": {fmt.Sprint(f.carrier)}, "trip_id": {fmt.Sprint(f.trip)}, "active": {"false"}, "warehouse_id": {fmt.Sprint(f.from)}, "name": {"N"}, "kind": {"ITEMS"}, "limit": {"1"}, "effect": {"WARN"}, "back": {"true"},
		"place": {fmt.Sprint("C", f.shop)}, "coordinates": {"1, 1"}}
	before := f.everythingNow()
	for path, may := range map[string]string{
		"/distribution/loads": "loader", loadAt(planned) + "/documents": "loader", loadAt(planned) + "/" + f.part(planned, sold, "remove"): "loader", loadAt(planned) + "/" + f.part(planned, sold, "earlier"): "loader", loadAt(planned) + "/suggest": "router", loadAt(planned) + "/places": "loader",
		loadAt(planned) + "/carrier": "loader dispatcher half", loadAt(planned) + "/trip": "planner", loadAt(planned) + "/dispatch": "dispatcher half", loadAt(planned) + "/cancel": "loader dispatcher half", loadAt(planned) + "/finish": "dispatcher half",
		loadAt(sent) + "/" + f.part(sent, moved, "arrive"): "storekeeper deliverer", loadAt(sent) + "/" + f.part(sent, moved, "fail"): "storekeeper dispatcher half",
		"/distribution/planning/rules": "ruler", fmt.Sprintf("/distribution/planning/rules/%d/active", rule): "ruler",
	} {
		for _, who := range []string{"nobody", "watcher", "loader", "ruler", "dispatcher", "half", "planner", "deliverer", "storekeeper", "router", "payer", "stranger"} {
			if slices.Contains(strings.Fields(may), who) {
				continue
			}
			code := f.people[who].do(http.MethodPost, path, form, nil).Code
			require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusBadRequest}, code, "%s %s", who, path)
			require.Equal(t, before, f.everythingNow(), "%s %s", who, path)
		}
		require.NotContains(t, f.fetch("watcher", loadAt(planned))+f.fetch("watcher", loadAt(sent)), `action="`+path+`"`)
	}
	// A deliverer may complete deliveries, and this is a transfer.
	_, said := f.people["deliverer"].tell(loadAt(sent)+"/"+f.part(sent, moved, "arrive"), nil)
	require.Contains(t, messages(said), "Your rights do not cover this document")
	require.Equal(t, before, f.everythingNow())
	for _, path := range []string{loadAt(planned), "/distribution/loads", fmt.Sprintf("/distribution/loads/new?warehouse_id=%d", f.from), "/distribution/planning/rules"} {
		require.NotEqual(t, http.StatusOK, f.people["nobody"].do(http.MethodGet, path, nil, nil).Code, path)
		require.NotContains(t, stranger.do(http.MethodGet, path, nil, nil).Body.String(), f.suffix, path)
	}
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, loadAt(planned), nil, nil).Code)
	// Documents of one load are not found through another.
	require.Equal(t, http.StatusNotFound, f.people["loader"].do(http.MethodPost, loadAt(planned)+"/"+f.part(sent, moved, "remove"), nil, nil).Code)
}

// TestALoadThatAnEarlierReleaseSentIsFinished: such loads name goods without a document. They are found, and either their
// goods leave the stock now or they never left.
func TestALoadThatAnEarlierReleaseSentIsFinished(t *testing.T) {
	f := newLoadSuite(t)
	old := func(number, status string, to any) int64 {
		load := f.id(`INSERT INTO loads(company_id,load_number,origin_warehouse_id,destination_warehouse_id,destination_city,status,created_by) VALUES($1,$2,$3,$4,'Bandung',$5,$6) RETURNING id`, f.company, number, f.from, to, status, f.staff())
		for i, state := range []string{"DRAFT", "CANCELLED"} {
			shipment := f.id(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by) VALUES($1,$2,$3,'DELIVERY',$4) RETURNING id`, f.company, fmt.Sprint(number, "-", i), state, f.staff())
			f.exec(`INSERT INTO load_items(company_id,load_id,shipment_id,product_id,quantity) VALUES($1,$2,$3,$4,2)`, f.company, load, shipment, f.bolts)
		}
		return load
	}
	gone, never, home := old("LOAD-1", "DISPATCHED", nil), old("LOAD-2", "IN_TRANSIT", nil), old("LOAD-3", "IN_TRANSIT", f.to)
	require.Contains(t, f.fetch("dispatcher", "/distribution/loads"), "sent and never finished")
	list := f.fetch("dispatcher", "/distribution/loads?status=DISPATCHED")
	for _, load := range []int64{gone, never, home} {
		require.Contains(t, list, loadAt(load))
	}
	finish := func(load int64, arrived bool, reason string) string {
		_, said := f.people["dispatcher"].tell(loadAt(load)+"/finish", url.Values{"arrived": {fmt.Sprint(arrived)}, "reason": {reason}, "version": {f.text(`SELECT EXTRACT(EPOCH FROM updated_at)::text FROM loads WHERE id=$1`, load)}})
		return messages(said)
	}
	state := func(load int64) string {
		return f.text(`SELECT v.state||' '||(SELECT STRING_AGG(s.status,' ' ORDER BY s.id) FROM shipments s JOIN load_items i ON i.shipment_id=s.id WHERE i.load_id=v.id) FROM v_loads v WHERE v.id=$1`, load)
	}
	require.Contains(t, f.does("dispatcher", gone, "finish"), "The load is finished")
	require.Equal(t, "DELIVERED DELIVERED CANCELLED", state(gone))
	require.Equal(t, "18@10", f.here(f.from, f.bolts), "what is in a cancelled shipment stayed")
	require.Equal(t, "1180 0 20", f.ledger(), "goods for a customer are sold")
	require.Contains(t, finish(gone, true, ""), "This load has moved on")
	require.Contains(t, finish(never, false, ""), "Give a reason")
	require.Contains(t, finish(never, false, "it was a test"), "The load is finished")
	require.Equal(t, "CANCELLED CANCELLED CANCELLED", state(never))
	require.Contains(t, finish(home, true, ""), "The load is finished")
	require.Equal(t, "16@10 2@10", f.here(f.from, f.bolts)+" "+f.here(f.to, f.bolts), "goods for an own warehouse are there")
	require.Equal(t, "1180 0 20", f.ledger())
	f.agrees()
	require.NotContains(t, f.fetch("dispatcher", "/distribution/loads"), "sent and never finished")

	// A shipment can belong to a delivery order. Its goods left the books when that was confirmed, and do not leave twice.
	delivery := f.ordered(f.seller, f.company, f.shop, f.from, 2, f.bolts)
	twice := old("LOAD-5", "DISPATCHED", nil)
	_, said := f.seller.tell(fmt.Sprintf("/logistics/shipments/%d/order", f.id(`SELECT MIN(shipment_id) FROM load_items WHERE load_id=$1`, twice)), url.Values{"order": {"DELIVERY " + f.text(`SELECT doc_number FROM delivery_orders WHERE id=$1`, delivery)}})
	require.Contains(t, messages(said), "The shipment was saved")
	require.Equal(t, "14@10", f.here(f.from, f.bolts))
	page := f.people["dispatcher"].do(http.MethodGet, loadAt(twice), nil, nil).Body.String()
	require.Contains(t, page, f.text(`SELECT doc_number FROM delivery_orders WHERE id=$1`, delivery))
	require.Equal(t, 2, strings.Count(page, "belum diketahui / not known"), "nobody knows its weight and volume")
	require.Contains(t, finish(twice, true, ""), "The load is finished")
	require.Equal(t, "DELIVERED DELIVERED CANCELLED", state(twice))
	require.Equal(t, "14@10", f.here(f.from, f.bolts))
	require.Equal(t, "1160 0 40", f.ledger())

	// One that was only planned names no document, so it does not leave.
	ready := old("LOAD-4", "READY", nil)
	f.does("loader", ready, "carrier", "carrier_id", fmt.Sprint(f.carrier))
	_, said = f.people["dispatcher"].tell(loadAt(ready)+"/dispatch", nil)
	require.Contains(t, messages(said), "There is nothing on this load yet")
	require.Contains(t, f.fetch("loader", loadAt(ready)), "These goods have no document")
	f.does("loader", ready, "cancel", "reason", "made again")
	require.Equal(t, "CANCELLED CANCELLED CANCELLED", state(ready), "no other page would end its shipments")
}

// TestLoadsInAnyOrder does random steps with loads, their documents and the stock, several at once, and compares the
// ledger with the goods after each round.
func TestLoadsInAnyOrder(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f := newLoadSuite(t)
			dice := rand.New(rand.NewSource(seed)) //nolint:gosec // a test that can be repeated
			_, err := f.goods.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: "MORE" + f.suffix, WarehouseID: f.from, ProductID: f.bolts, Qty: 80, UnitCost: 10, ActorID: f.staff()})
			require.NoError(t, err)
			f.arrive(f.from, f.milk, "LATER", 9, 60, 100) // at the same cost, so that averages have no more decimals than the ledger
			var workers [3]map[string]*sweepClient
			for i := range workers {
				workers[i] = map[string]*sweepClient{}
				for _, who := range []string{"loader", "dispatcher", "storekeeper", "deliverer"} {
					workers[i][who] = f.signIn(who)
				}
			}
			steps := 0
			for range 12 {
				var documents []string
				for range 2 {
					if dice.Intn(2) == 0 {
						documents = append(documents, f.sold([]int64{f.shop, f.stall}[dice.Intn(2)], 1+dice.Intn(2), []int64{f.milk, f.bolts}[dice.Intn(2)]))
					} else {
						documents = append(documents, f.moved("MILK", fmt.Sprint(1+dice.Intn(3)), "BOLT", fmt.Sprint(1+dice.Intn(3))))
					}
				}
				load := f.load(documents...)
				f.does("loader", load, "carrier", "carrier_id", fmt.Sprint(f.carrier))
				var wg sync.WaitGroup
				for i := range workers {
					target := f.id(`SELECT id FROM loads WHERE company_id=$1 ORDER BY id DESC OFFSET $2 LIMIT 1`, f.company, min(int64(dice.Intn(3)), f.id(`SELECT COUNT(*)-1 FROM loads WHERE company_id=$1`, f.company)))
					document := f.id(`SELECT COALESCE((SELECT id FROM load_documents WHERE load_id=$1 ORDER BY id OFFSET $2 LIMIT 1),0)`, target, dice.Intn(2))
					choice := []struct {
						who, path string
						form      url.Values
					}{
						{"dispatcher", "/dispatch", nil}, {"dispatcher", "/dispatch", nil}, {"dispatcher", "/cancel", url.Values{"reason": {"x"}}}, {"loader", fmt.Sprintf("/documents/%d/remove", document), nil},
						{"storekeeper", fmt.Sprintf("/documents/%d/arrive", document), nil}, {"deliverer", fmt.Sprintf("/documents/%d/arrive", document), nil},
						{"storekeeper", fmt.Sprintf("/documents/%d/fail", document), url.Values{"reason": {"x"}, "back": {"true"}}}, {"dispatcher", fmt.Sprintf("/documents/%d/fail", document), url.Values{"reason": {"y"}, "back": {fmt.Sprint(dice.Intn(2) == 0)}}},
					}[dice.Intn(8)]
					wg.Go(func() {
						if code, page := workers[i][choice.who].tell(loadAt(target)+choice.path, choice.form); code >= http.StatusInternalServerError || strings.Contains(messages(page), "went wrong") {
							t.Errorf("%s %s: %d %s", choice.who, choice.path, code, messages(page))
						}
					})
					steps++
				}
				wg.Wait()
				f.agrees()
			}
			require.NotZero(t, f.id(`SELECT COUNT(*) FROM v_loads WHERE company_id=$1 AND state='IN_TRANSIT' OR company_id=$1 AND state='DELIVERED'`, f.company), "some left")
			require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM v_load_documents d JOIN v_loads l ON l.id=d.load_id WHERE d.company_id=$1 AND (l.state='PLANNED' AND d.state<>'WAITING' OR l.state='IN_TRANSIT' AND d.state='WAITING')`, f.company), "a load leaves as a whole")
		})
	}
}

// TestALoadLeavesWhileItsTripChanges: a trip, its loads and their documents are locked in one order, so people who change
// them at the same moment wait for each other and never for ever. Whoever comes second sees what the first has done.
func TestALoadLeavesWhileItsTripChanges(t *testing.T) {
	f := newLoadSuite(t)
	other := f.trips.plan(f.trips.vehicle("B 2 LD", ""), f.trips.driver("SARI"))
	for i, change := range []string{"off", "off", "another load", "another load", "its delivery", "its delivery", "one more", "one more", "cancel", "cancel"} {
		sold, more := f.sold(f.shop, 1, f.bolts), f.sold(f.stall, 1, f.bolts)
		load := f.load(sold)
		number := f.text(`SELECT load_number FROM loads WHERE id=$1`, load)
		f.does("planner", load, "trip", "trip_id", fmt.Sprint(other))
		waits := f.load(f.moved("MILK", "1"))
		sender, planner, loader := f.signIn("dispatcher"), f.signIn("planner"), f.signIn("loader")
		var sent, said string
		send := func() { _, sent = sender.tell(loadAt(load)+"/dispatch", nil) }
		stop := f.trips.stop(other, 1)
		do := map[string]func(){
			"off": func() { _, said = planner.tell(fmt.Sprintf("%s/stops/%d/remove", tripAt(other), stop), nil) },
			"another load": func() {
				_, said = planner.tell(tripAt(other)+"/stops", url.Values{"document": {"LOAD " + f.text(`SELECT load_number FROM loads WHERE id=$1`, waits)}})
			},
			"its delivery": func() { _, said = planner.tell(tripAt(f.trip)+"/stops", url.Values{"document": {sold}}) },
			"one more":     func() { _, said = loader.tell(loadAt(load)+"/documents", url.Values{"document": {more}}) },
			"cancel":       func() { _, said = loader.tell(loadAt(load)+"/cancel", url.Values{"reason": {"rain"}}) },
		}[change]
		first, second := send, do
		if i%2 == 1 {
			first, second = do, send
		}
		// Both wait for what this holds, in that order.
		lock, held := `SELECT 1 FROM trips WHERE id=$1 FOR UPDATE`, other
		if change == "its delivery" {
			lock, held = `SELECT 1 FROM delivery_orders WHERE id=$1 FOR UPDATE`, f.id(`SELECT delivery_order_id FROM load_documents WHERE load_id=$1`, load)
		}
		f.queue(lock, held, first, second)
		for _, page := range []string{sent, said} {
			require.NotContains(t, messages(page), "went wrong", change)
		}
		how := f.how(load)
		switch {
		case change == "off" && i%2 == 1:
			require.Contains(t, messages(sent), "Choose its trip or its carrier first")
			require.Equal(t, "PLANNED: DELIVERY WAITING", how)
		case change == "cancel" && i%2 == 1:
			require.Contains(t, messages(sent), "This load has moved on")
			require.Equal(t, "CANCELLED: DELIVERY BACK", how)
		case change == "one more" && i%2 == 1:
			require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT, DELIVERY IN_TRANSIT", how, "it was on board in time")
		default:
			require.Contains(t, messages(sent), "The load has left", change)
			require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT", how)
		}
		switch change {
		case "its delivery":
			require.Contains(t, messages(said), "is on load "+number)
		case "another load":
			require.Contains(t, messages(said), "The stop was added")
		}
		f.exec(`DELETE FROM trip_stops WHERE trip_id=$1`, other)
	}
}
