//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

// books is a factory with accounts of its own for everything, so that what other suites post does not matter.
type books struct {
	*factory
	center                                                  int64
	stock, goods, progress, loss, work, suppliers, variance int64
}

func newBooks(t *testing.T, rate string) *books {
	f := &books{factory: newFactory(t, "full")}
	f.center = f.setUp()
	f.approve("v1")
	t.Cleanup(func() { f.exec(`DELETE FROM account_mappings WHERE company_id=$1`, f.company) }) // other suites look for one account a key
	n := 0
	own := func(module, key, kind string) int64 {
		n++
		account := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3,$4) RETURNING id`, fmt.Sprint("B", n, "-", f.suffix[8:]), key, kind, f.company)
		f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, module, key, account, f.company)
		return account
	}
	f.stock, f.progress = own("INVENTORY", "inventory.adjustment.inventory", "ASSET"), own("INVENTORY", "manufacturing.wip.inventory", "ASSET")
	f.goods, f.loss = own("INVENTORY", "manufacturing.finished_goods.inventory", "ASSET"), own("INVENTORY", "inventory.adjustment.loss", "EXPENSE")
	f.work, f.suppliers, f.variance = own("INVENTORY", "manufacturing.work.absorbed", "EXPENSE"), own("INVENTORY", "manufacturing.subcontract.cost", "EXPENSE"), own("INVENTORY", "manufacturing.variance", "EXPENSE")
	if rate != "" {
		f.rates(rate)
	}
	return f
}

func (f *books) rates(rate string) {
	f.t.Helper()
	f.tells(f.c, "/mrp/work-centers", url.Values{"code": {"BENCH"}, "name": {"Bangku kerja"}, "capacity_hours_per_day": {"8"}, "change": {"true"}, "active": {"true"}, "hourly_rate": {rate}}, "The workplace was saved")
}

// step is the address for reports on a step of an order.
func (f *books) step(order int64, name string) string {
	return fmt.Sprintf("/mrp/work-orders/%d/operations/%d/report", order, f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name=$2`, order, name))
}

func (f *books) reports(order int64, step string, minutes, good, scrap string, finished bool) {
	f.t.Helper()
	form := url.Values{"run_minutes": {minutes}, "good_quantity": {good}, "scrap_quantity": {scrap}}
	if finished {
		form.Set("complete", "true")
	}
	f.tells(f.operator, f.step(order, step), form, "The report was saved")
}

func (f *books) takes(path, quantity string) {
	f.t.Helper()
	f.tells(f.operator, path+"/complete", url.Values{"quantity": {quantity}, "idempotency_key": {key()}}, "Saved")
}

func (f *books) closes(path, leftover string) {
	f.t.Helper()
	form := url.Values{"close": {"true"}}
	if leftover != "" {
		form.Set("leftover", leftover)
	}
	f.tells(f.c, path+"/complete", form, "Saved")
}

// agrees compares the ledger with what there is: goods, material at the workplace, and work that no goods have taken yet.
// Goods have more decimals than a journal, so a cent or two may lie between them while orders are open.
func (f *books) agrees(when string, cents float64) {
	f.t.Helper()
	number := func(text string) float64 {
		n, err := strconv.ParseFloat(text, 64)
		require.NoError(f.t, err)
		return n
	}
	worth := func(warehouse int64, product string) float64 {
		return number(f.text(`SELECT COALESCE(SUM(qty*avg_cost),0)::text FROM inventory_balances WHERE warehouse_id=$1 AND product_id::text LIKE $2`, warehouse, product))
	}
	left := number(f.text(`SELECT (COALESCE((SELECT SUM(c.amount) FROM mrp_work_order_costs c JOIN mrp_work_orders o ON o.id=c.work_order_id WHERE o.company_id=$1 AND o.status NOT IN ('CLOSED','CANCELLED')),0)-COALESCE((SELECT SUM(e.work_cost) FROM mrp_production_events e JOIN mrp_work_orders o ON o.id=e.work_order_id WHERE o.company_id=$1 AND o.status NOT IN ('CLOSED','CANCELLED')),0))::text`, f.company))
	require.InDelta(f.t, worth(f.wip, "%")+left, number(f.account(f.progress)), cents+0.00001, "work in progress, %s", when)
	require.InDelta(f.t, worth(f.store, fmt.Sprint(f.table)), number(f.account(f.goods)), 0.015, "finished goods, %s", when)
	require.Equal(f.t, "0", f.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1`, f.company))
}

// TestTheWholeCostOfAnOrder: material, minutes, a step at a supplier, goods in parts, a report that was wrong, pieces that
// were scrapped, and an order that closes before all are made. The ledger agrees with the goods all the way.
func TestTheWholeCostOfAnOrder(t *testing.T) {
	f := newBooks(t, "47")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 7.77)
	order, path := f.order("10")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "20", "1", ""), "The material was issued")
	f.agrees("material", 0.01)

	// 75 minutes at 47 an hour are 58.75.
	f.reports(order, "Rakit", "75", "4", "1", false)
	require.Equal(t, "58.75 -58.75", f.text(`SELECT TRIM_SCALE(SUM(amount))::text FROM mrp_work_order_costs WHERE work_order_id=$1`, order)+" "+f.account(f.work))
	f.agrees("minutes", 0.01)

	// The painting is done elsewhere: ten for 33.33, of which four come back.
	paint := f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Cat'`, order)
	supplier := f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company)
	f.tells(f.c, "/mrp/subcontract-operations", url.Values{"operation_id": {fmt.Sprint(paint)}, "supplier_id": {fmt.Sprint(supplier)}, "quantity": {"10"}, "cost": {"33.33"}}, "Sent to the supplier")
	require.Equal(t, "0", f.account(f.suppliers), "nothing has come back")
	out := fmt.Sprintf("/mrp/subcontract-operations/%d", f.id(`SELECT id FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	f.tells(f.c, out+"/receive", url.Values{"quantity": {"4"}}, "Received from the supplier")
	require.Equal(t, "-13.33", f.account(f.suppliers))
	f.agrees("a supplier", 0.01)

	// Four goods take what was done for four: 80 for legs, 3.108 for paint, 58.75 and 13.33.
	f.takes(path, "4")
	require.Equal(t, "4@38.797", f.stocked(f.store, f.table))
	require.Equal(t, "155.19", f.account(f.goods))
	f.agrees("four goods", 0.02)
	page := f.page(f.c, path+"/dispatch")
	require.Contains(t, page, "Work and machines")
	require.NotContains(t, f.page(f.operator, path+"/dispatch"), "Work and machines", "what an hour costs is not for everybody")

	// Somebody reports 100 minutes instead of 10, and takes it back.
	f.reports(order, "Rakit", "100", "0", "", false)
	require.Equal(t, "-137.08", f.account(f.work))
	wrong := f.id(`SELECT MAX(id) FROM mrp_operation_reports WHERE work_order_id=$1`, order)
	f.tells(f.operator, fmt.Sprintf("%s/reports/%d/take-back", path, wrong), url.Values{"reason": {"one zero too many"}}, "The report was taken back")
	require.Equal(t, "-58.75", f.account(f.work))
	f.agrees("a report taken back", 0.02)
	f.reports(order, "Rakit", "40", "5", "", true) // 31.33

	// Of the six that are still at the supplier five are good, and one is not paid for.
	f.tells(f.c, out+"/receive", url.Values{"quantity": {"6"}, "inspect": {"true"}}, "Received from the supplier")
	require.Equal(t, "-13.33", f.account(f.suppliers), "they are not accepted yet")
	f.tells(f.c, out+"/judge", url.Values{"accepted": {"5"}, "refused": {"1"}}, "The outcome of the inspection was saved")
	require.Equal(t, "-30", f.account(f.suppliers))
	require.Equal(t, "RECEIVED 9 1", f.text(`SELECT status||' '||TRIM_SCALE(received_quantity)||' '||TRIM_SCALE(rejected_quantity) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	f.agrees("the rest of the supplier", 0.02)

	// Seven goods have 7/9 of 90.08 and of 30, which are 93.40, and four of them have taken 72.08.
	f.takes(path, "3")
	require.Equal(t, "21.32", f.text(`SELECT work_cost::text FROM mrp_production_events WHERE work_order_id=$1 ORDER BY id DESC LIMIT 1`, order))
	f.agrees("seven goods", 0.02)

	// It ends there. One of the legs is broken, the others are used up as well; the work for two more is a difference.
	f.closes(path, "used")
	require.Equal(t, "CLOSED 0", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order)+" "+f.account(f.progress))
	f.agrees("closed", 0)
	require.Equal(t, "62.33", f.account(f.loss), "six legs and 0.3 l")
	require.NotEqual(t, "0", f.account(f.variance))
	// All that went in is somewhere.
	require.Equal(t, f.text(`SELECT TRIM_SCALE(207.77+90.08+30)::text`), f.text(`SELECT TRIM_SCALE(SUM(l.debit-l.credit))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=ANY($2)`, f.company, []int64{f.goods, f.loss, f.variance}))
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Difference when it closed")
	f.tells(f.c, fmt.Sprintf("%s/reports/%d/take-back", path, wrong+1), url.Values{"reason": {"late"}}, "Nobody is working on this order")
}

// TestAnOrderThatMakesEverythingLeavesNothing: the last goods take the rest, however the parts were rounded, and minutes
// that were taken back after goods had taken them come off those that follow.
func TestAnOrderThatMakesEverythingLeavesNothing(t *testing.T) {
	f := newBooks(t, "100")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	order, path := f.order("3")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "6", "0.3", ""), "The material was issued")
	f.reports(order, "Rakit", "60", "", "", false) // 100 for the whole order, as nobody said for how many
	f.takes(path, "1")
	f.takes(path, "1")
	require.Equal(t, "33.33 33.34", f.text(`SELECT STRING_AGG(work_cost::text,' ' ORDER BY id) FROM mrp_production_events WHERE work_order_id=$1`, order))
	f.reports(order, "Rakit", "3", "3", "", true)
	first := f.id(`SELECT MIN(id) FROM mrp_operation_reports WHERE work_order_id=$1`, order)
	f.tells(f.operator, fmt.Sprintf("%s/reports/%d/take-back", path, first), url.Values{"reason": {"another order"}}, "The report was taken back")
	f.agrees("less work than goods have taken", 0.01)
	f.takes(path, "1")
	// 5 for three minutes, less the 66.67 that two goods have: 21 for its material leave no more than that to take off.
	require.Equal(t, "-21", f.text(`SELECT TRIM_SCALE(work_cost)::text FROM mrp_production_events WHERE work_order_id=$1 ORDER BY id DESC LIMIT 1`, order))
	f.agrees("three goods", 0.01)
	f.closes(path, "")
	require.Equal(t, "0 -40.67", f.account(f.progress)+" "+f.account(f.variance))

	order, path = f.order("3")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "6", "0.3", ""), "The material was issued")
	f.reports(order, "Rakit", "10", "4", "", true) // 16.67, and one table too many
	for range 3 {
		f.takes(path, "1")
	}
	require.Equal(t, "4.17 4.17 8.33", f.text(`SELECT STRING_AGG(work_cost::text,' ' ORDER BY id) FROM mrp_production_events WHERE work_order_id=$1`, order))
	f.closes(path, "")
	require.Equal(t, "0 -40.67", f.account(f.progress)+" "+f.account(f.variance), "nothing was left")
	f.agrees("two orders", 0)
}

// TestCentsOfRounding: journals are in cents and goods are not. What comes together is taken out when an order closes, once
// there is an account for it.
func TestCentsOfRounding(t *testing.T) {
	f := newBooks(t, "")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 0.34)
	drips := func() {
		t.Helper()
		_, path := f.order("10")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "20", "", ""), "The material was issued")
		for range 10 { // 0.034 each
			f.tells(f.operator, path+"/materials/issue", f.issues(path, "", "0.1", ""), "The material was issued")
		}
		f.takes(path, "10")
		f.closes(path, "")
	}
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, f.variance)
	drips()
	require.Equal(t, "-0.04", f.account(f.progress), "as before")
	f.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, f.variance)
	drips()
	require.Equal(t, "0 -0.08", f.account(f.progress)+" "+f.account(f.variance), "also what the first has left")
	f.agrees("closed", 0)
	drips()
	require.Equal(t, "0 -0.12", f.account(f.progress)+" "+f.account(f.variance))

	// The other way round: it goes in at once, and comes out one by one.
	_, path := f.order("10")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "20", "1", ""), "The material was issued")
	for range 10 { // 20.034 each
		f.takes(path, "1")
	}
	require.Equal(t, "0.04", f.account(f.progress))
	f.closes(path, "")
	require.Equal(t, "0 -0.08", f.account(f.progress)+" "+f.account(f.variance))
}

// TestWithoutARateOrAnAccountWorkCostsNothing, as it always did.
func TestWithoutARateOrAnAccountWorkCostsNothing(t *testing.T) {
	f := newBooks(t, "60")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	supplier := f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company)
	makes := func() string {
		t.Helper()
		order, path := f.order("1")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "2", "0.1", ""), "The material was issued")
		f.reports(order, "Rakit", "30", "1", "", true)
		f.tells(f.c, "/mrp/subcontract-operations", url.Values{"operation_id": {fmt.Sprint(f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Cat'`, order))}, "supplier_id": {fmt.Sprint(supplier)}, "quantity": {"1"}, "cost": {"7"}}, "Sent to the supplier")
		f.tells(f.c, fmt.Sprintf("/mrp/subcontract-operations/%d/receive", f.id(`SELECT MAX(id) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company)), url.Values{"quantity": {"1"}}, "Received from the supplier")
		f.takes(path, "1")
		f.closes(path, "")
		f.agrees("closed", 0)
		return f.text(`SELECT TRIM_SCALE(work_cost)::text FROM mrp_production_events WHERE work_order_id=$1`, order)
	}
	require.Equal(t, "37", makes())
	off := func(account int64, off bool) { f.exec(`UPDATE accounts SET is_active=$2 WHERE id=$1`, account, !off) }
	off(f.work, true)
	require.Contains(t, f.page(f.c, "/mrp/wip-locations/manage"), "no account was chosen for work")
	require.Equal(t, "7", makes())
	off(f.suppliers, true)
	require.Equal(t, "0", makes())
	off(f.work, false)
	off(f.suppliers, false)
	off(f.variance, true)
	require.Equal(t, "0", makes(), "an order could not be closed")
	off(f.variance, false)
	f.rates("")
	require.Equal(t, "7", makes())
	f.tells(f.c, "/mrp/work-centers", url.Values{"code": {"BENCH"}, "name": {"Bangku kerja"}, "capacity_hours_per_day": {"8"}, "change": {"true"}, "active": {"true"}, "hourly_rate": {"-1"}}, "The cost of an hour cannot be below zero")

	// An order that has work in it does not close into an account that is gone.
	f.rates("60")
	order, path := f.order("1")
	f.reports(order, "Rakit", "30", "1", "", true)
	off(f.variance, true)
	f.tells(f.c, path+"/complete", url.Values{"close": {"true"}}, "An account for this posting is not set up yet")
	off(f.variance, false)
	f.closes(path, "")
	require.Equal(t, "CANCELLED 0 30", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order)+" "+f.account(f.progress)+" "+f.account(f.variance))
}

// TestAReportIsTakenBack: by whom, when, and what happens to the steps.
func TestAReportIsTakenBack(t *testing.T) {
	f := newBooks(t, "60")
	f.user("second", f.company, "mrp.operator")
	second := f.signIn("second")
	order, path := f.order("4")
	steps := func() string {
		return f.text(`SELECT STRING_AGG(name||' '||status||' '||TRIM_SCALE(actual_run_minutes)||' '||TRIM_SCALE(good_quantity)||' '||(completed_at IS NOT NULL),', ' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order)
	}
	last := func() string {
		return fmt.Sprintf("%s/reports/%d/take-back", path, f.id(`SELECT MAX(id) FROM mrp_operation_reports WHERE work_order_id=$1`, order))
	}
	why := url.Values{"reason": {"wrong order"}}
	f.reports(order, "Rakit", "10", "2", "", false)
	f.reports(order, "Rakit", "15", "2", "1", true)
	require.Equal(t, "Rakit COMPLETED 25 4 true, Cat READY 0 0 false", steps())
	finishing := last()
	f.tells(f.operator, finishing, url.Values{"reason": {" "}}, "Write the reason")
	f.tells(second, finishing, why, "Only whoever reported")
	require.Equal(t, http.StatusForbidden, f.reader.do(http.MethodPost, finishing, why, nil).Code)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, finishing, why, nil).Code)
	_, elsewhere := f.order("1")
	f.tells(f.c, strings.Replace(finishing, path, elsewhere, 1), why, "Not found in this company")

	f.reports(order, "Cat", "5", "", "", false)
	painted := last()
	f.tells(f.operator, finishing, why, "The step after it has been worked on")
	f.tells(f.c, painted, why, "The report was taken back")
	require.Equal(t, "Rakit COMPLETED 25 4 true, Cat READY 0 0 false", steps())
	f.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'WORK_ORDER',$2,'dirt',$3)`, f.company, order, f.boss)
	f.tells(f.operator, finishing, why, "dirt")
	f.exec(`UPDATE qms_holds SET status='RELEASED',released_at=NOW(),released_by=$2 WHERE company_id=$1`, f.company, f.boss)
	require.LessOrEqual(t, f.atOnce("operator", finishing, why), 2)
	require.Equal(t, "Rakit IN_PROGRESS 10 2 false, Cat PENDING 0 0 false", steps(), "once")
	require.Equal(t, "-10", f.account(f.work))
	f.tells(f.operator, f.step(order, "Cat"), url.Values{"run_minutes": {"1"}}, "waits for the one before it")
	f.tells(f.operator, finishing, why, "This report has been taken back already")
	page := f.page(f.operator, path+"/dispatch")
	require.Contains(t, page, "operator: wrong order")
	f.agrees("taken back", 0)

	// A program sends a report again with its key, and other minutes under the same key are refused.
	send := func(body string) int {
		f.operator.key = "report-1"
		defer func() { f.operator.key = "" }()
		return f.operator.sendJSON(http.MethodPost, f.step(order, "Rakit"), body).Code
	}
	require.Equal(t, http.StatusOK, send(`{"run_minutes":20,"good_quantity":1}`))
	require.Equal(t, http.StatusOK, send(`{"run_minutes":20,"good_quantity":1}`))
	require.Equal(t, http.StatusBadRequest, send(`{"run_minutes":21,"good_quantity":1}`))
	require.Equal(t, "Rakit IN_PROGRESS 30 3 false, Cat PENDING 0 0 false", steps())

	// What an earlier release has written down is one report.
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", ""), "The material was issued")
	f.takes(path, "4")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "More goods were received than were reported as good at this step")
}

// TestGoodsOfASupplierAreInspected: a step under inspection has ways out, and the invoice for the service settles the cost.
func TestGoodsOfASupplierAreInspected(t *testing.T) {
	f := newBooks(t, "")
	order, path := f.order("10")
	step := fmt.Sprint(f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Rakit'`, order))
	supplier, other := f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company), f.id(`INSERT INTO suppliers(code,name) VALUES($1,'Other') RETURNING id`, "OTHER"+f.suffix)
	service := func(number string, of int64, isService bool, currency string) {
		id := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,is_service,currency) VALUES($1,$2,'APPROVED',$3,$4,$5) RETURNING id`, number+f.suffix, of, f.company, isService, currency)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,10,12.5)`, id, f.table)
	}
	service("JASA", supplier, true, "IDR")
	service("BARANG", supplier, false, "IDR")
	service("LAIN", other, true, "IDR")
	service("DOLAR", supplier, true, "USD")
	send := func(number, cost, want string) string {
		t.Helper()
		f.tells(f.c, "/mrp/subcontract-operations", url.Values{"operation_id": {step}, "supplier_id": {fmt.Sprint(supplier)}, "quantity": {"10"}, "cost": {cost}, "service_order": {number + f.suffix}}, want)
		return fmt.Sprintf("/mrp/subcontract-operations/%d", f.id(`SELECT COALESCE(MAX(id),0) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	}
	for _, wrong := range []string{"BARANG", "LAIN", "NONE"} {
		send(wrong, "", "That supplier has no order for a service with this number")
	}
	send("DOLAR", "", "Enter the agreed cost, in the currency of the company")
	at := send("jasa", "", "Sent to the supplier")
	require.Equal(t, "125", f.text(`SELECT TRIM_SCALE(sent_cost)::text FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	require.Contains(t, f.page(f.c, path+"/dispatch"), "JASA"+f.suffix)
	state := func() string {
		return f.text(`SELECT status||' '||TRIM_SCALE(received_quantity)||' '||TRIM_SCALE(inspecting_quantity)||' '||TRIM_SCALE(rejected_quantity) FROM mrp_subcontract_operations WHERE company_id=$1 ORDER BY id LIMIT 1`, f.company)
	}
	judge := func(accepted, back, refused, want string) {
		t.Helper()
		f.tells(f.c, at+"/judge", url.Values{"accepted": {accepted}, "back": {back}, "refused": {refused}}, want)
	}
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, at+"/judge", nil, nil).Code)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/judge", nil, nil).Code)
	judge("1", "", "", "Not that much is being inspected")

	// With an inspection of quality, that has to pass.
	inspection := f.id(`INSERT INTO qms_inspections(company_id,name,reference_module,reference_id,status,created_by,updated_by) VALUES($1,'x','WORK_ORDER',$2,'IN_PROGRESS',$3,$3) RETURNING id`, f.company, order, f.boss)
	f.tells(f.c, at+"/receive", url.Values{"quantity": {"8"}, "inspection_id": {fmt.Sprint(inspection)}}, "Received from the supplier")
	require.Equal(t, "INSPECTING 8 8 0", state())
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Save the outcome")
	judge("8", "", "", "Its inspection has not passed")
	judge("8", "1", "", "Not that much is being inspected")
	judge("-1", "", "", "Enter a quantity above zero")
	judge("", "2", "", "The outcome of the inspection was saved")
	require.Equal(t, "INSPECTING 6 6 0", state())
	f.exec(`UPDATE qms_inspections SET status='HOLD' WHERE id=$1`, inspection)
	f.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'WORK_ORDER',$2,'dirt',$3)`, f.company, order, f.boss)
	judge("6", "", "", "Its inspection has not passed")
	f.exec(`UPDATE qms_holds SET status='RELEASED',released_at=NOW(),released_by=$2 WHERE company_id=$1`, f.company, f.boss)
	judge("5", "", "1", "The outcome of the inspection was saved")
	require.Equal(t, "SENT 5 0 1", state(), "four are still there")
	require.Equal(t, "-62.5", f.account(f.suppliers))

	// Two people take the last ones at the same moment.
	require.Equal(t, 2, f.atOnce("boss", at+"/receive", url.Values{"quantity": {"4"}}), "both are told")
	require.Equal(t, "RECEIVED 9 0 1", state())
	require.Equal(t, "-112.5 112.5", f.account(f.suppliers)+" "+f.account(f.progress))
	f.tells(f.c, at+"/receive", url.Values{"quantity": {"1"}}, "No open delivery of that size")

	// The invoice of the service goes to where the step was credited, and what it charges more stays there.
	f.billsBeforeGoods(f.company)
	f.controlAccounts()
	f.user("clerk", f.company, "finance.ap.view", "finance.ap.create", "finance.ap.post")
	bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,po_id,company_id,currency,subtotal,total,status,due_at) SELECT 'BILL'||$1,o.supplier_id,o.id,$2,'IDR',125,125,'DRAFT',NOW() FROM pos o WHERE o.number='JASA'||$1 RETURNING id`, f.suffix, f.company)
	f.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,po_line_id,product_id,description,quantity,unit_price,subtotal,total) SELECT $1,l.id,l.product_id,'x',10,12.5,125,125 FROM po_lines l JOIN ap_invoices i ON i.po_id=l.po_id WHERE i.id=$1`, bill)
	_, said := f.signIn("clerk").tell(fmt.Sprintf("/finance/ap/invoices/%d/post", bill), nil)
	require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ap_invoices WHERE id=$1`, bill), said)
	require.Equal(t, "12.5", f.account(f.suppliers))
	note := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,created_by) VALUES($1,$2,$3,$4) RETURNING id`, "NOTE"+f.suffix, supplier, bill, f.boss)
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		return hooks.HandleDebitNotePosted(t.Context(), tx, procurement.DebitNotePostedEvent{ID: note, APInvoiceID: bill, POID: f.id(`SELECT po_id FROM ap_invoices WHERE id=$1`, bill), BaseAmount: 12.5, PostedAt: time.Now()})
	}))
	require.Equal(t, "0", f.account(f.suppliers), "a debit note goes to where its invoice went")

	// Goods that come after an order has closed are an expense, as the invoice says.
	late := send("", "20", "That supplier has no order")
	require.Equal(t, at, late)
	f.tells(f.c, "/mrp/subcontract-operations", url.Values{"operation_id": {step}, "supplier_id": {fmt.Sprint(supplier)}, "quantity": {"2"}, "cost": {"20"}}, "Sent to the supplier")
	late = fmt.Sprintf("/mrp/subcontract-operations/%d", f.id(`SELECT MAX(id) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	f.closes(path, "")
	require.Equal(t, "0 112.5", f.account(f.progress)+" "+f.account(f.variance))
	f.tells(f.c, late+"/receive", url.Values{"quantity": {"2"}}, "Received from the supplier")
	require.Equal(t, "0 0", f.account(f.progress)+" "+f.account(f.suppliers))
}

// sends gives ten pieces of the first step of an order to the supplier for 100, and returns the address of that.
func (f *books) sends(order int64) string {
	f.t.Helper()
	form := url.Values{"operation_id": {fmt.Sprint(f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Rakit'`, order))}, "supplier_id": {fmt.Sprint(f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company))}, "quantity": {"10"}, "cost": {"100"}}
	f.tells(f.c, "/mrp/subcontract-operations", form, "Sent to the supplier")
	return fmt.Sprintf("/mrp/subcontract-operations/%d", f.id(`SELECT MAX(id) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
}

// inspects makes an inspection of quality of an order that has a result.
func (f *books) inspects(order int64, status string) string {
	return fmt.Sprint(f.id(`INSERT INTO qms_inspections(company_id,name,reference_module,reference_id,status,created_by,updated_by) VALUES($1,$3,'WORK_ORDER',$2,$3,$4,$4) RETURNING id`, f.company, order, status, f.boss))
}

// outside is a step at a supplier: how much of it has come back, is being inspected, and was refused.
func (f *books) outside(at string) string {
	return f.text(`SELECT status||' '||TRIM_SCALE(received_quantity)||' '||TRIM_SCALE(inspecting_quantity)||' '||TRIM_SCALE(rejected_quantity) FROM mrp_subcontract_operations WHERE $1='/mrp/subcontract-operations/'||id`, at)
}

// TestEachDeliveryHasItsInspection: goods that passed say nothing about those that came with them, before them, or for
// another order.
func TestEachDeliveryHasItsInspection(t *testing.T) {
	f := newBooks(t, "")
	order, path := f.order("10")
	another, _ := f.order("10")
	at := f.sends(order)
	receive := func(inspection, want string) {
		t.Helper()
		f.tells(f.c, at+"/receive", url.Values{"quantity": {"5"}, "inspection_id": {inspection}}, want)
	}
	last := func() string {
		return f.text(`SELECT MAX(id)::text FROM mrp_subcontract_deliveries WHERE company_id=$1`, f.company)
	}
	judge := func(delivery, accepted, back, want string) {
		t.Helper()
		f.tells(f.c, at+"/judge", url.Values{"delivery_id": {delivery}, "accepted": {accepted}, "back": {back}}, want)
	}
	receive(f.inspects(another, "PASSED"), "its inspection was not found for these goods")
	receive(f.inspects(order, "FAILED"), "Received from the supplier")
	bad := last()
	passed := f.inspects(order, "PASSED")
	receive(passed, "Received from the supplier")
	good := last()
	require.Equal(t, "INSPECTING 10 10 0", f.outside(at))
	page := f.page(f.c, path+"/dispatch")
	require.Contains(t, page, `name="delivery_id" value="`+bad+`"`)
	require.Contains(t, page, ">FAILED</a>")

	judge("", "10", "", "There are several deliveries; choose which one")
	judge(bad, "5", "", "Its inspection has not passed")
	judge(good, "10", "", "Not that much is being inspected")
	judge(good, "5", "", "The outcome of the inspection was saved")
	require.Equal(t, "INSPECTING 10 5 0 -50", f.outside(at)+" "+f.account(f.suppliers))
	judge(good, "5", "", "Not that much is being inspected")
	judge("", "5", "", "Its inspection has not passed") // there is one only
	judge(bad, "", "5", "The outcome of the inspection was saved")
	receive(passed, "its inspection was not found for these goods") // it was about others
	theirs := newBooks(t, "")
	elsewhere, _ := theirs.order("10")
	theirs.tells(theirs.c, theirs.sends(elsewhere)+"/receive", url.Values{"quantity": {"1"}, "inspect": {"true"}}, "Received from the supplier")
	require.Equal(t, http.StatusBadRequest, f.c.do(http.MethodPost, at+"/judge", url.Values{"accepted": {"1"}, "delivery_id": {theirs.text(`SELECT MAX(id)::text FROM mrp_subcontract_deliveries WHERE company_id=$1`, theirs.company)}}, nil).Code)
	second := f.sends(order)
	f.tells(f.c, second+"/receive", url.Values{"quantity": {"1"}, "inspect": {"true"}}, "Received from the supplier")
	judge(last(), "1", "", "Not that much is being inspected") // it is one of the other goods
	receive("", "Received from the supplier")
	require.Equal(t, "RECEIVED 10 0 0 -100", f.outside(at)+" "+f.account(f.suppliers))
}

// TestWorkOfASupplierIsBookedOnce, however often a program or a browser sends it.
func TestWorkOfASupplierIsBookedOnce(t *testing.T) {
	f := newBooks(t, "")
	order, path := f.order("10")
	at := f.sends(order)
	for _, form := range strings.SplitAfter(f.page(f.c, path+"/dispatch"), "</form>") {
		if strings.Contains(form, `action="/mrp/subcontract-operations`) {
			require.Contains(t, form, `name="idempotency_key"`)
		}
	}
	program := f.signIn("boss")
	twice := func(key, path, body, other string) {
		t.Helper()
		program.key = key
		for range 2 {
			w := program.sendJSON(http.MethodPost, path, body)
			require.Less(t, w.Code, 300, w.Body.String())
		}
		w := program.sendJSON(http.MethodPost, path, other)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "the key of another one")
	}
	step, supplier := f.id(`SELECT operation_id FROM mrp_subcontract_operations WHERE company_id=$1`, f.company), f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company)
	sent := fmt.Sprintf(`{"operation_id":%d,"supplier_id":%d,"quantity":`, step, supplier)
	twice("s", "/mrp/subcontract-operations", sent+`3,"cost":9}`, sent+`3,"cost":8}`)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM mrp_subcontract_operations WHERE company_id=$1`, f.company), "the first, and one with a key")

	twice("r", at+"/receive", `{"quantity":4}`, `{"quantity":4,"inspect":true}`)
	require.Equal(t, "SENT 4 0 0", f.outside(at))
	twice("i", at+"/receive", `{"quantity":4,"inspect":true}`, `{"quantity":3,"inspect":true}`)
	require.Equal(t, "INSPECTING 8 4 0", f.outside(at))
	twice("j", at+"/judge", `{"accepted":1,"back":1}`, `{"accepted":1,"refused":1}`)
	require.Equal(t, "INSPECTING 7 2 0", f.outside(at))
	twice("t", at+"/take-back", `{"delivery_id":`+f.text(`SELECT MIN(id)::text FROM mrp_subcontract_deliveries WHERE company_id=$1`, f.company)+`,"back":2,"reason":"rust"}`, `{"back":2,"reason":"dust"}`)
	require.Equal(t, "INSPECTING 5 2 0", f.outside(at))
	require.Equal(t, "-30", f.account(f.suppliers), "three of ten")

	// The same form at the same moment.
	form := url.Values{"quantity": {"2"}, "idempotency_key": {key()}}
	require.Equal(t, 2, f.atOnce("boss", at+"/receive", form))
	require.Equal(t, "INSPECTING 7 2 0 -50", f.outside(at)+" "+f.account(f.suppliers))
}

// TestAcceptedGoodsOfASupplierAreTakenBack, with what they have cost.
func TestAcceptedGoodsOfASupplierAreTakenBack(t *testing.T) {
	f := newBooks(t, "")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	order, path := f.order("10")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "20", "1", ""), "The material was issued")
	at := f.sends(order)
	f.tells(f.c, at+"/receive", url.Values{"quantity": {"10"}}, "Received from the supplier")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "was that wrong?")
	f.takes(path, "4")
	require.Equal(t, "-100 186", f.account(f.suppliers)+" "+f.account(f.progress))
	back := func(back, refused, reason, want string) {
		t.Helper()
		f.tells(f.c, at+"/take-back", url.Values{"back": {back}, "refused": {refused}, "reason": {reason}}, want)
	}
	back("3", "", "", "Write the reason")
	back("", "", "rust", "Enter a quantity above zero")
	back("-3", "", "rust", "Enter a quantity above zero")
	back("8", "3", "rust", "Not that much of this delivery was accepted")
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, at+"/take-back", nil, nil).Code)
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/take-back", nil, nil).Code)
	back("3", "1", "rust", "The accepted goods were taken back")
	require.Equal(t, "SENT 6 0 1 -60", f.outside(at)+" "+f.account(f.suppliers))
	f.agrees("four went back", 0)
	f.tells(f.c, at+"/receive", url.Values{"quantity": {"3"}}, "Received from the supplier")
	require.Equal(t, "RECEIVED 9 0 1 -90", f.outside(at)+" "+f.account(f.suppliers))
	f.takes(path, "6")
	require.Equal(t, "90", f.text(`SELECT TRIM_SCALE(SUM(work_cost))::text FROM mrp_production_events WHERE work_order_id=$1`, order))
	f.agrees("all goods", 0)
	f.closes(path, "")
	require.Equal(t, "0 0", f.account(f.progress)+" "+f.account(f.variance))
	require.NotContains(t, f.page(f.c, path+"/dispatch"), "was that wrong?")
	back("1", "", "rust", "Ask for a debit note")
}

// TestGoodsFromBeforeThereWasAnAccount cost nothing, as minutes from before do, whether they stay, go back or come again.
// Those that were accepted later cost their part.
func TestGoodsFromBeforeThereWasAnAccount(t *testing.T) {
	f := newBooks(t, "")
	order, path := f.order("10")
	at := f.sends(order)
	receive := func(quantity string) string {
		t.Helper()
		f.tells(f.c, at+"/receive", url.Values{"quantity": {quantity}}, "Received from the supplier")
		return f.text(`SELECT MAX(id)::text FROM mrp_subcontract_deliveries WHERE company_id=$1`, f.company)
	}
	back := func(delivery, quantity string) {
		t.Helper()
		f.tells(f.c, at+"/take-back", url.Values{"delivery_id": {delivery}, "back": {quantity}, "reason": {"rust"}}, "The accepted goods were taken back")
	}
	booked := func() string { return f.account(f.progress) + " " + f.account(f.suppliers) }
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, f.suppliers)
	before := receive("10")
	f.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, f.suppliers)
	back(before, "1")
	require.Equal(t, "0 0", booked(), "nothing was paid for it")
	back(before, "3")
	after := receive("4")
	require.Equal(t, "40 -40", booked(), "four of ten for 100")
	back(before, "1")
	require.Equal(t, "40 -40", booked())
	back(after, "1")
	require.Equal(t, "30 -30", booked())
	receive("2")
	require.Equal(t, "RECEIVED 10 0 0 50 -50", f.outside(at)+" "+booked())
	back(after, "3")
	require.Equal(t, "20 -20", booked())
	f.closes(path, "")
	require.Equal(t, "0 20", f.account(f.progress)+" "+f.account(f.variance))
}

// TestCostsOfSuppliersAreAnExpense: goods that come after an order has closed are not credited anywhere, so what their
// invoice says has to stay where an expense belongs.
func TestCostsOfSuppliersAreAnExpense(t *testing.T) {
	f := newBooks(t, "")
	f.user("accountant", f.company, "finance.gl.view", "finance.gl.edit", "org.edit")
	c := f.signIn("accountant")
	owed := fmt.Sprint(f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Owed','LIABILITY',$2) RETURNING id`, "OWED"+f.suffix[8:], f.company))
	const page = "/accounting/account-mappings?own=1"
	choose := func(key string, account int64) url.Values {
		return url.Values{"opened:INVENTORY:" + key: {fmt.Sprint(account)}, "INVENTORY:" + key: {owed}}
	}
	w := c.do(http.MethodPost, page, choose("manufacturing.subcontract.cost", f.suppliers), nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "cannot receive this posting")
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, choose("manufacturing.work.absorbed", f.work), nil).Code, "wages may still be owed")
}

// TestCentsOfStockCounts: a count of material that orders hold is posted in cents, too.
func TestCentsOfStockCounts(t *testing.T) {
	f := newBooks(t, "")
	gain := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Found','REVENUE',$2) RETURNING id`, "FOUND"+f.suffix[8:], f.company)
	f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('INVENTORY','inventory.adjustment.gain',$1,$2)`, gain, f.company)
	f.user("counter", f.company, "inventory.view", "inventory.edit")
	f.receives(f.leg, "", 0, 100, 3.333)
	f.receives(f.paint, "P", 90, 10, 0.34)
	_, waits := f.order("1") // nothing of it is ever counted
	f.tells(f.operator, waits+"/materials/issue", f.issues(waits, "", "0.1", ""), "The material was issued")
	for range 8 {
		_, path := f.order("1")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "3", "0.1", ""), "The material was issued")
		f.count(f.wip, f.leg, "2", "")
		f.takes(path, "1")
		f.closes(path, "used")      // it has a leg that is not there
		f.agrees("one more", 0.006) // half a cent, as one order is open
	}
	require.NotEqual(t, "0", f.account(f.loss))
	f.closes(waits, "returned")
	require.Equal(t, "0", f.account(f.progress))
	f.agrees("closed", 0)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM mrp_count_roundings WHERE company_id=$1 AND taken_by IS NULL`, f.company))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM mrp_work_order_roundings WHERE company_id=$1 AND taken_by IS NULL`, f.company), "the last has what is left of all")
}

// TestTheAverageOfCheapGoodsLeavesAFewRupiah, as the guide says: it has four decimals, so for many pieces their value is not
// what was posted. That is no more than half of the last decimal for each piece, and closing orders does not take it out.
func TestTheAverageOfCheapGoodsLeavesAFewRupiah(t *testing.T) {
	f := newBooks(t, "")
	arrives := func(quantity, cost float64) {
		t.Helper()
		stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			_, err := stock.PostAdjustmentTx(t.Context(), tx, inventory.AdjustmentInput{Code: "SCREWS" + key(), WarehouseID: f.store, ProductID: f.leg, Qty: quantity, UnitCost: cost, ActorID: f.boss, RefModule: "SUITE", SkipIntegration: true})
			return err
		}))
	}
	issues := func(tables, legs string) string {
		t.Helper()
		_, path := f.order(tables)
		f.tells(f.operator, path+"/materials/issue", f.issues(path, legs, "", ""), "The material was issued")
		return path
	}
	arrives(100000, 0.3333)
	one := issues("10000", "20000") // 6,666.00
	arrives(70000, 0.7777)
	two := issues("33333", "66666") // at 0.5407 they are 36,046.31
	require.Equal(t, "42712.31 86666@0.4928", f.account(f.progress)+" "+f.stocked(f.wip, f.leg), "which is worth 42,709.00")
	f.closes(one, "used")
	f.closes(two, "used")
	require.Equal(t, "0@0", f.stocked(f.wip, f.leg))
	left, err := strconv.ParseFloat(f.account(f.progress), 64)
	require.NoError(t, err)
	require.InDelta(t, 0, left, 86666*0.00005+0.01)
	require.Equal(t, 3.3, left, "if nothing is left, the guide has to say so")
}

// TestPeopleCostAnOrderAtOnce: reports, goods, a report that is taken back and the end of the order come at the same time.
func TestPeopleCostAnOrderAtOnce(t *testing.T) {
	f := newBooks(t, "47")
	f.receives(f.leg, "", 0, 200, 9.99)
	f.receives(f.paint, "P", 90, 10, 7.77)
	order, path := f.order("12")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "24", "1.2", ""), "The material was issued")
	f.reports(order, "Rakit", "13", "2", "", false)
	wrong := fmt.Sprintf("%s/reports/%d/take-back", path, f.id(`SELECT MAX(id) FROM mrp_operation_reports WHERE work_order_id=$1`, order))
	var both sync.WaitGroup
	send := func(who, path string, form url.Values) {
		c := f.signIn(who)
		both.Go(func() {
			if code := c.do(http.MethodPost, path, form, nil).Code; code != http.StatusSeeOther {
				t.Errorf("%s: %d", path, code)
			}
		})
	}
	for i := range 4 {
		send("operator", f.step(order, "Rakit"), url.Values{"run_minutes": {fmt.Sprint(7 + i)}, "good_quantity": {"1"}})
		send("operator", path+"/complete", url.Values{"quantity": {"1"}, "idempotency_key": {key()}})
	}
	send("operator", wrong, url.Values{"reason": {"wrong"}})
	send("boss", path+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}})
	both.Wait()
	f.agrees("whatever came first", 0.05)
	if f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order) != "CLOSED" {
		f.closes(path, "returned")
	}
	require.Equal(t, "0", f.account(f.progress))
	f.agrees("closed", 0)
	require.Equal(t, f.text(`SELECT TRIM_SCALE(SUM(actual_run_minutes))::text FROM mrp_work_order_operations WHERE work_order_id=$1`, order), f.text(`SELECT TRIM_SCALE(COALESCE(SUM(run_minutes),0))::text FROM mrp_operation_reports WHERE work_order_id=$1 AND reversed_at IS NULL`, order))

	// Two orders close at the same moment, and each cent is taken once.
	var paths []string
	for range 2 {
		_, path := f.order("1")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "2", "0.1", ""), "The material was issued")
		f.takes(path, "1")
		paths = append(paths, path)
	}
	for _, path := range paths {
		send("boss", path+"/complete", url.Values{"close": {"true"}})
	}
	both.Wait()
	require.Equal(t, "0", f.account(f.progress))
}
