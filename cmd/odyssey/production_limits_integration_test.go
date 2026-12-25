//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestLotsAreThoseThatWereNamed: a lot that is not there, or not with the order, is refused and not replaced.
func TestLotsAreThoseThatWereNamed(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "SOON", 5, 1, 10)
	f.receives(f.paint, "LATE", 90, 0.1, 10)
	first, one := f.order("2")
	_, two := f.order("2")
	lots := func() string {
		return f.text(`SELECT STRING_AGG(w.id::text||' '||l.lot_number||' '||TRIM_SCALE(l.qty_on_hand),', ' ORDER BY w.id,l.lot_number) FROM inventory_lots l JOIN warehouses w ON w.id=l.warehouse_id WHERE l.product_id=$1 AND l.qty_on_hand<>0`, f.paint)
	}
	before := lots()
	f.tells(f.c, one+"/materials/issue", f.issues(one, "4", "0.05", "LTAE"), "This lot is not in that warehouse")
	f.tells(f.c, one+"/materials/issue", f.issues(one, "4", "0.15", "LATE"), "holds less than that")
	require.Equal(t, before, lots())
	require.Equal(t, "none", f.stocked(f.wip, f.leg), "nor any of the other lines")

	f.tells(f.c, one+"/materials/issue", f.issues(one, "4", "0.1", "LATE"), "The material was issued")
	f.tells(f.c, two+"/materials/issue", f.issues(two, "4", "0.2", "SOON"), "The material was issued")
	f.tells(f.c, one+"/materials/return", f.issues(one, "", "0.1", "SOON"), "This order does not have that much of that lot")
	f.tells(f.c, one+"/materials/return", f.issues(one, "", "0.04", "LATE"), "The material went back")
	require.Equal(t, fmt.Sprintf("%d LATE 0.04, %d SOON 0.8, %d LATE 0.06, %d SOON 0.2", f.store, f.store, f.wip, f.wip), lots())

	// Whoever looks for a lot finds the orders that used it.
	f.tells(f.c, two+"/complete", url.Values{"quantity": {"1"}, "idempotency_key": {key()}}, "Saved")
	found := f.page(f.reader, "/mrp/genealogy?lot=soon")
	require.Contains(t, found, f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, first+1))
	require.NotContains(t, found, f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, first))
	for i, code := range []string{"MRP-RECEIPT-of-paint", "MRP-RECEIPT-99999999999999999999-1", "MRP-WIP-CONSUME-1"} { // as people write them
		lot := f.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='SOON' AND warehouse_id=$2`, f.paint, f.store)
		f.exec(`WITH t AS (INSERT INTO inventory_tx(code,tx_type,warehouse_id,company_id,posted_at,created_by) VALUES($1,'ADJUST',$2,$3,NOW(),$4) RETURNING id) INSERT INTO inventory_tx_lines(tx_id,product_id,qty,lot_id) SELECT id,$5,$6,$7 FROM t`, code, f.store, f.company, f.boss, f.paint, i+1, lot)
	}
	require.Contains(t, f.page(f.reader, "/mrp/genealogy?lot=SOON"), f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, first+1))
}

// TestAnOrderThatHasLessThanItShould: a stock count found less, and booked it. The order goes on with what is there.
func TestAnOrderThatHasLessThanItShould(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	order, path := f.order("2")
	f.tells(f.c, path+"/materials/issue", f.issues(path, "4", "0.2", ""), "The material was issued")
	f.keepsBooks()
	f.count(f.wip, f.leg, "3", "")
	f.tells(f.c, path+"/materials/return", f.issues(path, "4", "", ""), "This order does not have that much material")
	f.tells(f.c, path+"/complete", url.Values{"quantity": {"2"}, "idempotency_key": {key()}}, "1 more has to be issued")
	f.tells(f.c, path+"/complete", url.Values{"quantity": {"1"}, "idempotency_key": {key()}}, "Saved")
	f.tells(f.c, path+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}}, "Saved")
	require.Equal(t, "CLOSED", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order))
	require.Equal(t, "97@10 0@0", f.stocked(f.store, f.leg)+" "+f.stocked(f.wip, f.leg))
	require.Equal(t, "0", f.account(f.wipAccount))
	require.Equal(t, "1", f.text(`SELECT meta->>'quantity' FROM audit_logs WHERE action='mrp.material.missing' AND entity_id=$1`, fmt.Sprint(order)))
}

// keepsBooks gives stock an account, and the factory somebody who counts it.
func (f *factory) keepsBooks() (stockAccount int64) {
	f.t.Helper()
	for key, kind := range map[string]string{"inventory.adjustment.inventory": "ASSET", "inventory.adjustment.gain": "REVENUE"} {
		account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite',$2) RETURNING id`, kind[:2]+f.suffix[8:], kind)
		f.mapping("INVENTORY", key, account)
		f.exec(`UPDATE account_mappings SET account_id=$1 WHERE module='INVENTORY' AND key=$2`, account, key) // also if the seed has it
	}
	f.user("counter", f.company, "inventory.view", "inventory.edit")
	return f.id(`SELECT account_id FROM account_mappings WHERE module='INVENTORY' AND key='inventory.adjustment.inventory'`)
}

// count and adjusts go through the pages of the stock.
func (f *factory) count(warehouse, product int64, physical, cost string) {
	f.t.Helper()
	f.document("/inventory/stock-takes", warehouse, url.Values{"product_id": {fmt.Sprint(product)}, "physical_qty": {physical}, "unit_cost": {cost}})
}

func (f *factory) adjusts(warehouse, product int64, quantity, cost string) {
	f.t.Helper()
	f.document("/inventory/adjustments", warehouse, url.Values{"product_id": {fmt.Sprint(product)}, "qty": {quantity}, "unit_cost": {cost}})
}

func (f *factory) document(page string, warehouse int64, line url.Values) {
	f.t.Helper()
	c := f.signIn("counter")
	at := c.do(http.MethodPost, page, url.Values{"warehouse_id": {fmt.Sprint(warehouse)}, "taken_at": {shared.BusinessToday().Format(time.DateOnly)}}, nil).Header().Get("Location")
	require.Regexp(f.t, page+`/\d+`, at)
	c.tell(at+"/lines", line)
	_, said := c.tell(at+"/post", nil)
	require.Equal(f.t, "POSTED", f.text(`SELECT status FROM (SELECT status FROM inventory_adjustments WHERE $1 LIKE '%adjustments/'||id UNION ALL SELECT status FROM inventory_stock_takes WHERE $1 LIKE '%stock-takes/'||id) d`, at), said)
}

// TestCountsWhereOrdersWork: what open orders hold is in the account of work in progress, and everything else in that of
// the stock, whatever the goods did in between.
func TestCountsWhereOrdersWork(t *testing.T) {
	bought := func(f *factory, warehouse, product int64, lot string, quantity float64) { // with the journal of a receipt
		t.Helper()
		hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
		stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, hooks)
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			_, err := stock.PostAdjustmentTx(t.Context(), tx, inventory.AdjustmentInput{Code: "BUY" + key(), WarehouseID: warehouse, ProductID: product, LotNumber: lot, Qty: quantity, UnitCost: 10, ActorID: f.boss, RefModule: "SUITE"})
			return err
		}))
	}
	setUp := func(t *testing.T) (f *factory, agrees func(step, inProgress string)) {
		f = newFactory(t, "full")
		f.setUp()
		f.approve("v1")
		stock := f.keepsBooks()
		return f, func(step, inProgress string) {
			t.Helper()
			require.Equal(t, inProgress, f.account(f.wipAccount), step)
			require.Equal(t, f.text(`SELECT TRIM_SCALE(ROUND(COALESCE(SUM(b.qty*b.avg_cost),0),2))::text FROM inventory_balances b JOIN warehouses w ON w.id=b.warehouse_id JOIN branches r ON r.id=w.branch_id WHERE r.company_id=$1 AND b.product_id IN ($2,$3)`, f.company, f.leg, f.paint),
				f.text(`SELECT TRIM_SCALE(SUM(l.debit-l.credit))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id IN ($1,$2) AND e.company_id=$3`, stock, f.wipAccount, f.company), "%s: the goods are worth what both accounts say", step)
		}
	}

	t.Run("orders that share a workplace", func(t *testing.T) {
		f, agrees := setUp(t)
		bought(f, f.store, f.leg, "", 100)
		bought(f, f.store, f.paint, "P", 10)
		_, one := f.order("3")
		_, two := f.order("2")
		f.tells(f.c, one+"/materials/issue", f.issues(one, "6", "0.3", ""), "The material was issued")
		f.tells(f.c, two+"/materials/issue", f.issues(two, "4", "0.2", ""), "The material was issued")
		agrees("ten legs and half a litre", "105")
		f.count(f.wip, f.leg, "7", "")
		agrees("three are gone", "75")
		f.count(f.wip, f.leg, "9", "")
		agrees("two were found", "95")
		f.count(f.wip, f.leg, "12", "16")
		agrees("three more, dearer, one of which no order holds", "120")
		f.adjusts(f.wip, f.leg, "-1", "")
		agrees("one breaks", "120")
		f.tells(f.c, one+"/materials/return", f.issues(one, "1", "", ""), "The material went back")
		f.tells(f.c, one+"/complete", url.Values{"quantity": {"2"}, "idempotency_key": {key()}}, "Saved")
		f.count(f.wip, f.paint, "0.1", "")
		f.tells(f.c, one+"/complete", url.Values{"close": {"true"}, "leftover": {"used"}}, "Saved")
		f.count(f.wip, f.leg, "2", "")
		agrees("one order is closed, and of the four legs of the other two are there", f.text(`SELECT TRIM_SCALE(ROUND(SUM(qty*avg_cost),2))::text FROM inventory_balances WHERE warehouse_id=$1`, f.wip))
		f.tells(f.c, two+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}}, "Saved")
		agrees("nobody works", "0")
		f.count(f.wip, f.leg, "5", "10")
		agrees("legs that nobody holds", "0")
	})

	t.Run("goods that cost nothing", func(t *testing.T) { // they make what the orders hold cheaper
		f, agrees := setUp(t)
		bought(f, f.store, f.leg, "", 100)
		_, order := f.order("2")
		f.tells(f.c, order+"/materials/issue", f.issues(order, "4", "", ""), "The material was issued")
		f.count(f.wip, f.leg, "8", "0")
		agrees("four more", "20")
		f.tells(f.c, order+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}}, "Saved")
		agrees("nobody works", "0")
	})

	t.Run("a store that was named by mistake", func(t *testing.T) {
		f, agrees := setUp(t)
		other := f.warehouse(f.company, "M")
		bought(f, other, f.leg, "", 100)
		bought(f, f.store, f.leg, "", 20)
		f.exec(`UPDATE mrp_wip_locations SET active=FALSE WHERE company_id=$1`, f.company)
		f.tells(f.c, "/mrp/wip-locations", url.Values{"warehouse_id": {fmt.Sprint(f.store)}, "wip_warehouse_id": {fmt.Sprint(other)}, "work_center_id": {""}}, "The warehouse for work in progress was saved")
		_, one := f.order("1")
		f.tells(f.c, one+"/materials/issue", f.issues(one, "2", "", ""), "The material was issued")
		f.count(other, f.leg, "101", "")
		agrees("two of them are held, and all of those are there", "20")
		f.tells(f.c, one+"/materials/return", f.issues(one, "2", "", ""), "The material went back")
		f.count(other, f.leg, "97", "")
		agrees("the order holds nothing any more", "0")
	})

	t.Run("goods that came to the workplace in another way", func(t *testing.T) {
		f, agrees := setUp(t)
		bought(f, f.store, f.leg, "", 100)
		bought(f, f.wip, f.leg, "", 50)
		_, one := f.order("1")
		f.tells(f.c, one+"/materials/issue", f.issues(one, "2", "", ""), "The material was issued")
		f.count(f.wip, f.leg, "42", "")
		agrees("ten of those that were bought", "20")
		f.tells(f.c, one+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}}, "Saved")
		agrees("closed", "0")
	})
}

// TestAStepIsReportedOnce: the page remembers what was reported when it was made. And a report is another version of the
// order for whoever signs it, while a schedule is not.
func TestAStepIsReportedOnce(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	order, path := f.order("20")
	version := func() string {
		text, _, err := mrp.NewComplianceService(f.pool, nil, false).CurrentRecordVersion(t.Context(), f.company, "WORK_ORDER", order)
		require.NoError(t, err)
		return text
	}
	before := version()
	f.tells(f.c, "/mrp/scheduling/run", nil, "The schedule was worked out")
	require.Equal(t, before, version())

	step := f.id(`SELECT MIN(id) FROM mrp_work_order_operations WHERE work_order_id=$1`, order)
	_, after, _ := strings.Cut(f.page(f.operator, path+"/dispatch"), `name="seen" value="`)
	seen, _, _ := strings.Cut(after, `"`)
	require.Equal(t, "READY/0/0/0/0", seen)
	report := url.Values{"run_minutes": {"30"}, "good_quantity": {"5"}, "seen": {seen}}
	at := fmt.Sprintf("%s/operations/%d/report", path, step)
	f.tells(f.operator, at, report, "The report was saved")
	require.NotEqual(t, before, version())
	f.tells(f.operator, at, report, "Somebody has just reported on this step")
	require.Equal(t, "30 5", f.text(`SELECT TRIM_SCALE(actual_run_minutes)||' '||TRIM_SCALE(good_quantity) FROM mrp_work_order_operations WHERE id=$1`, step))

	before = version()
	f.tells(f.c, fmt.Sprintf("/mrp/operations/%d/split", step), url.Values{"run_minutes": {"60"}}, "The step was split")
	require.NotEqual(t, before, version())
}

// TestWorkplacesInTwoShifts: a night shift is two parts of a day, and nobody works between them. What is not used any
// more can be used again.
func TestWorkplacesInTwoShifts(t *testing.T) {
	f := newFactory(t, "full")
	center := f.setUp()
	f.approve("v1")
	at := fmt.Sprintf("/mrp/work-centers/%d", center)
	for weekday := range 7 {
		f.tells(f.c, at+"/shifts", url.Values{"weekday": {fmt.Sprint(weekday)}, "start": {"9:00"}, "end": {"11:00"}, "capacity_hours": {"2"}}, "The hours were saved")
		f.tells(f.c, at+"/shifts", url.Values{"weekday": {fmt.Sprint(weekday)}, "start": {"22:00"}, "end": {"00:00"}, "capacity_hours": {"2"}}, "The hours were saved")
	}
	for _, times := range [][2]string{{"soon", "11:00"}, {"08:00", "17.00"}, {"08:00", "5 pm"}, {"08:00", "25:00"}} {
		f.tells(f.c, at+"/shifts", url.Values{"weekday": {"1"}, "start": {times[0]}, "end": {times[1]}, "capacity_hours": {"2"}}, "Write a time like 08:00")
	}
	f.tells(f.c, at+"/shifts", url.Values{"weekday": {"1"}, "start": {"22:00:00"}, "end": {"24:00:00"}, "capacity_hours": {"2"}}, "The hours were saved")
	require.Contains(t, f.page(f.reader, "/mrp/wip-locations/manage"), "22:00–24:00")
	order, _ := f.order("10") // 30 + 120 minutes and 10
	f.tells(f.c, "/mrp/scheduling/run", nil, "The schedule was worked out")
	times := func() string {
		return f.text(`SELECT STRING_AGG(TO_CHAR(scheduled_start_at AT TIME ZONE 'Asia/Jakarta','HH24:MI-')||TO_CHAR(scheduled_end_at AT TIME ZONE 'Asia/Jakarta','HH24:MI'),' ' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order)
	}
	require.Equal(t, "09:00-22:30 22:30-22:40", times())
	f.tells(f.c, at+"/calendar-exceptions", url.Values{"date": {shared.BusinessToday().Format(time.DateOnly)}, "capacity_hours": {"2"}, "note": {"half"}}, "The special day was saved")
	f.tells(f.c, "/mrp/scheduling/run", nil, "The schedule was worked out")
	require.Equal(t, "09:00-09:30 09:30-09:40", times(), "half as much in each part of the day, and the rest tomorrow")

	place := f.id(`SELECT id FROM mrp_wip_locations WHERE company_id=$1`, f.company)
	form := url.Values{"warehouse_id": {fmt.Sprint(f.store)}, "wip_warehouse_id": {fmt.Sprint(f.wip)}, "work_center_id": {""}}
	f.tells(f.c, "/mrp/wip-locations", form, "There is one")
	f.tells(f.c, fmt.Sprintf("/mrp/wip-locations/%d/deactivate", place), nil, "Not in use any more")
	other := f.warehouse(f.company, "O")
	form.Set("wip_warehouse_id", fmt.Sprint(other))
	f.tells(f.c, "/mrp/wip-locations", form, "The warehouse for work in progress was saved")
	require.Equal(t, fmt.Sprintf("%d true", other), f.text(`SELECT STRING_AGG(wip_warehouse_id||' '||active,', ') FROM mrp_wip_locations WHERE company_id=$1 AND active`, f.company))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM mrp_wip_locations WHERE company_id=$1`, f.company), "what is still in the first is work in progress")

	// The list of what quality holds leads to the order.
	f.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,status,created_by) VALUES($1,'WORK_ORDER',$2,'wobbles','ACTIVE',$3)`, f.company, order, f.boss)
	link := regexp.MustCompile(`href="(/mrp/work-orders/\d+[^"]*)"`).FindStringSubmatch(f.page(f.c, "/mrp/quality"))
	require.Len(t, link, 2)
	require.Contains(t, f.page(f.c, link[1]), "wobbles")
}

// TestPlanningFromDayToDay: what is in stock is not late, a draft is planned with the recipe that it will get, and what
// somebody has dismissed does not come back in the morning.
func TestPlanningFromDayToDay(t *testing.T) {
	f := newPlanner(t, "full")
	f.sells(3, -1)
	f.receives(f.table, "", 0, 50, 100)
	orders, findings := f.plans()
	require.Empty(t, orders+findings)

	f.exec(`UPDATE inventory_balances SET qty=0 WHERE product_id=$1`, f.table)
	f.exec(`UPDATE mrp_product_planning_policies SET safety_stock=5 WHERE product_id=$1 AND company_id=$2`, f.leg, f.company)
	f.exec(`UPDATE mrp_product_planning_policies SET active=FALSE WHERE product_id=$1 AND company_id=$2`, f.paint, f.company)
	_, findings = f.plans()
	require.Contains(t, findings, "PAINT NO_RULE 0.3")
	require.Contains(t, findings, "LEG LATE_ORDER")
	open := func() int64 {
		return f.id(`SELECT COUNT(*) FROM mrp_exceptions WHERE company_id=$1 AND status='OPEN'`, f.company)
	}
	f.exec(`UPDATE mrp_exceptions SET status='DISMISSED' WHERE company_id=$1 AND status='OPEN'`, f.company)
	planner := mrp.NewPlanningRunService(f.pool)
	for days := range 3 {
		_, err := planner.Run(t.Context(), f.company, f.boss, shared.BusinessToday().AddDate(0, 0, days))
		require.NoError(t, err)
		require.Zero(t, open(), "after %d days", days)
	}

	// The recipe of tomorrow has four legs. The draft was made with the one of today, and starts in five days.
	f.exec(`UPDATE sales_orders SET status='CANCELLED' WHERE company_id=$1`, f.company)
	f.exec(`UPDATE mrp_product_planning_policies SET safety_stock=0 WHERE company_id=$1`, f.company)
	day := func(days int) string { return shared.BusinessToday().AddDate(0, 0, days).Format(time.DateOnly) }
	f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {"10"}, "warehouse_id": {fmt.Sprint(f.store)}, "planned_start": {day(9)}, "planned_due": {day(12)}}, "The production order was created")
	f.tells(f.c, "/mrp/boms", url.Values{"product_id": {fmt.Sprint(f.table)}, "version": {"v2"}, "effective_from": {day(1)}, "scrap_pct": {"0"}, "change_reason": {"wobbles"}, "line_product": {f.label(f.leg)}, "line_quantity": {"4"}, "line_scrap_pct": {"0"}}, "The recipe was saved as a draft")
	f.approve("v2")
	orders, _ = f.plans()
	require.Equal(t, "LEG 40 in 9", orders)
}

// TestPlanningOfALargeCompany has to end long before a request does, whatever has been made in earlier years.
func TestPlanningOfALargeCompany(t *testing.T) {
	f := newFactory(t, "full")
	f.exec(`INSERT INTO products(sku,name,category_id,unit_id,price) SELECT 'BIG'||n||$1,'Big '||n,(SELECT MIN(id) FROM categories),(SELECT MIN(id) FROM units),1 FROM generate_series(1,2000) n`, f.suffix)
	first := f.id(`SELECT MIN(id) FROM products WHERE sku LIKE 'BIG%'||$1`, f.suffix)
	// The first 500 are made of eight of the others.
	f.exec(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,active,scrap_pct,revision_status,approved_by,approved_at,created_by) SELECT $1,$2+n,'v1',CURRENT_DATE-900,TRUE,0,'DRAFT',$3,NOW(),$3 FROM generate_series(0,499) n`, f.company, first, f.boss)
	f.exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity,scrap_pct) SELECT b.id,$2+500+((b.product_id-$2)*8+k)%1500,1+k,0 FROM mrp_boms b,generate_series(0,7) k WHERE b.company_id=$1`, f.company, first)
	f.exec(`UPDATE mrp_boms SET revision_status='APPROVED' WHERE company_id=$1`, f.company)
	f.exec(`INSERT INTO mrp_product_planning_policies(company_id,product_id,warehouse_id,order_type,lead_days,safety_stock,lot_sizing,lot_quantity,active,created_by) SELECT $1,$2+n,$3,CASE WHEN n<500 THEN 'MAKE' ELSE 'BUY' END,3,n%7,'LOT_FOR_LOT',0,TRUE,$4 FROM generate_series(0,549) n`, f.company, first, f.store, f.boss)
	customer := f.id(`INSERT INTO customers(company_id,code,name,created_by) VALUES($1,$2,'Toko',$3) RETURNING id`, f.company, key(), f.boss)
	f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,expected_delivery_date,status,created_by) SELECT 'SOB'||n||$4,$1,$2,CURRENT_DATE,CURRENT_DATE+n%60,'CONFIRMED',$3 FROM generate_series(1,1000) n`, f.company, customer, f.boss, f.suffix)
	f.exec(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) SELECT o.id,$2+(o.id*5+k)%2000,1+k,'PCS',1,1,k,$3 FROM sales_orders o,generate_series(1,5) k WHERE o.company_id=$1`, f.company, first, f.store)
	f.exec(`INSERT INTO pos(number,supplier_id,status,currency,company_id,expected_warehouse_id,expected_date) SELECT 'POB'||n||$3,(SELECT MIN(id) FROM suppliers WHERE company_id=$1),'APPROVED','IDR',$1,$2,CURRENT_DATE+n%60 FROM generate_series(1,1000) n`, f.company, f.store, f.suffix)
	f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) SELECT id,$2+id%2000,3,5 FROM pos WHERE company_id=$1`, f.company, first)
	f.exec(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,created_by,status,planned_start_date,planned_due_date) SELECT $1,'WOB'||n||$3,b.product_id,b.id,$2,5,$4,CASE WHEN n<=1000 THEN 'RELEASED' ELSE 'CLOSED' END,CURRENT_DATE+n%30,CURRENT_DATE+n%30+3 FROM generate_series(1,6000) n JOIN mrp_boms b ON b.company_id=$1 AND b.product_id=$5+n%500`, f.company, f.store, f.suffix, f.boss, first)
	f.exec(`INSERT INTO mrp_material_movements(company_id,work_order_id,product_id,source_warehouse_id,destination_warehouse_id,quantity,movement_type,idempotency_key,created_by) SELECT $1,o.id,l.component_product_id,$2,$3,1,'ISSUE','b'||l.id||'-'||k,$4 FROM mrp_work_orders o JOIN mrp_bom_lines l ON l.bom_id=o.bom_id,generate_series(1,2) k WHERE o.company_id=$1`, f.company, f.store, f.wip, f.boss)
	f.exec(`ANALYZE`)

	planner := mrp.NewPlanningRunService(f.pool)
	for range 2 { // the second finds what the first has stored
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		started := time.Now()
		run, err := planner.Run(ctx, f.company, f.boss, shared.BusinessToday())
		cancel()
		require.NoError(t, err)
		t.Logf("%d orders and %d findings in %s", len(run.Recommendations), len(run.Issues), time.Since(started).Round(time.Millisecond))
		require.EqualValues(t, len(run.Recommendations), f.id(`SELECT COUNT(*) FROM mrp_planning_recommendations WHERE run_id=$1`, run.ID))
		f.exec(`UPDATE mrp_exceptions SET status='DISMISSED' WHERE company_id=$1 AND status='OPEN'`, f.company)
	}
	f.page(f.c, "/mrp/exceptions")
}
