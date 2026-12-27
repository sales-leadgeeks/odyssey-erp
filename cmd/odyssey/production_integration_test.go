//go:build integration

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// factory is a company that makes tables of two legs and 0.1 l of paint, with the accounts that it takes.
type factory struct {
	*httpSuite
	company, boss           int64
	store, wip              int64
	table, leg, paint       int64
	c, operator, reader     *sweepClient
	stranger                *sweepClient
	wipAccount, lossAccount int64
}

func newFactory(t *testing.T, profile string) *factory {
	f := &factory{httpSuite: newHTTPSuiteFor(t, profile)}
	f.company, _, _ = f.httpSuite.company("A")
	other, _, _ := f.httpSuite.company("Z")
	f.boss = f.user("boss", f.company, "mrp.manage")
	f.user("operator", f.company, "mrp.operator")
	f.user("reader", f.company, "mrp.view")
	f.user("stranger", other, "mrp.manage")
	f.c, f.operator, f.reader, f.stranger = f.signIn("boss"), f.signIn("operator"), f.signIn("reader"), f.signIn("stranger")
	f.store, f.wip = f.warehouse(f.company, "S"), f.warehouse(f.company, "Q")
	category, unit := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "K"+f.suffix), f.id(`INSERT INTO units(code,name) VALUES($1,'pcs') RETURNING id`, "N"+f.suffix)
	product := func(name string, lots bool) int64 { // of all companies
		return f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,track_batch) VALUES($1,$2,$3,$4,1,$5) RETURNING id`, name+f.suffix, name, category, unit, lots)
	}
	f.table, f.leg, f.paint = product("TABLE", true), product("LEG", false), product("PAINT", true)
	account := func(code, kind string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite',$2) RETURNING id`, code+f.suffix[8:], kind)
	}
	mapped := func(key, kind string) int64 { // another test may have mapped it before
		f.mapping("INVENTORY", key, account(fmt.Sprint(len(key), "-"), kind))
		return f.id(`SELECT account_id FROM account_mappings WHERE module='INVENTORY' AND key=$1 AND company_id IS NULL`, key)
	}
	mapped("manufacturing.finished_goods.inventory", "ASSET")
	f.wipAccount, f.lossAccount = mapped("manufacturing.wip.inventory", "ASSET"), mapped("inventory.adjustment.loss", "EXPENSE")
	return f
}

// tells posts a form and wants a text on the page that follows.
func (f *factory) tells(c *sweepClient, path string, form url.Values, want string) string {
	f.t.Helper()
	_, said := c.tell(path, form)
	require.Contains(f.t, said, want, path)
	return said
}

func (f *factory) page(c *sweepClient, path string) string {
	f.t.Helper()
	w := c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}})
	require.Equal(f.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

// receives puts goods of a lot into a warehouse, as a receipt would.
func (f *factory) receives(product int64, lot string, days int, quantity, cost float64) {
	f.t.Helper()
	expires := shared.BusinessToday().AddDate(0, 0, days)
	in := inventory.AdjustmentInput{Code: fmt.Sprint("IN-", lot, "-", product), WarehouseID: f.store, ProductID: product, Qty: quantity, UnitCost: cost, ActorID: f.boss, RefModule: "SUITE", SkipIntegration: true, LotNumber: lot}
	if lot != "" {
		in.ExpiryDate = &expires
	}
	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	require.NoError(f.t, pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := stock.PostAdjustmentTx(f.t.Context(), tx, in)
		return err
	}))
}

func (f *factory) stocked(warehouse, product int64) string {
	return f.text(`SELECT COALESCE((SELECT TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost) FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),'none')`, warehouse, product)
}

func (f *factory) account(id int64) string {
	return f.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.company_id=$2`, id, f.company)
}

func (f *factory) label(product int64) string {
	return f.text(`SELECT sku||' — '||name FROM products WHERE id=$1`, product)
}

// workplace, recipe and routing as somebody enters them on the pages.
func (f *factory) setUp() (center int64) {
	f.t.Helper()
	f.tells(f.c, "/mrp/work-centers", url.Values{"code": {"BENCH"}, "name": {"Bangku kerja"}, "capacity_hours_per_day": {"8"}}, "The workplace was saved")
	center = f.id(`SELECT id FROM mrp_work_centers WHERE company_id=$1`, f.company)
	f.tells(f.c, "/mrp/wip-locations", url.Values{"warehouse_id": {fmt.Sprint(f.store)}, "wip_warehouse_id": {fmt.Sprint(f.wip)}, "work_center_id": {""}, "name": {""}}, "The warehouse for work in progress was saved")
	f.tells(f.c, "/mrp/boms", url.Values{"product_id": {fmt.Sprint(f.table)}, "version": {"v1"}, "effective_from": {shared.BusinessToday().Format(time.DateOnly)}, "scrap_pct": {"0"}, "change_reason": {"first"},
		"line_product": {f.label(f.leg), "PAINT" + f.suffix}, "line_quantity": {"2", "0.1"}, "line_scrap_pct": {"0", ""}}, "The recipe was saved as a draft")
	f.tells(f.c, "/mrp/routings", url.Values{"product_id": {fmt.Sprint(f.table)}, "code": {""}, "version": {"v1"}, "step_name": {"Rakit", "Cat"}, "step_work_center_id": {fmt.Sprint(center), fmt.Sprint(center)}, "step_setup_minutes": {"30", "0"}, "step_run_minutes": {"6", "10"}, "step_per_piece": {"true", "false"}, "step_yield_pct": {"50", "100"}}, "The steps were saved")
	return center
}

func (f *factory) approve(version string) {
	f.t.Helper()
	f.tells(f.c, fmt.Sprintf("/mrp/boms/%d/approve", f.id(`SELECT id FROM mrp_boms WHERE company_id=$1 AND version=$2`, f.company, version)), url.Values{"change_reason": {"agreed"}}, "The recipe was approved")
}

// order makes and starts an order for so many tables.
func (f *factory) order(quantity string) (int64, string) {
	f.t.Helper()
	f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {quantity}, "warehouse_id": {fmt.Sprint(f.store)}}, "The production order was created")
	id := f.id(`SELECT MAX(id) FROM mrp_work_orders WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/mrp/work-orders/%d", id)
	f.tells(f.c, path+"/release", nil, "The production order was released")
	f.tells(f.operator, path+"/start", nil, "Production has started")
	return id, path
}

var keys struct {
	sync.Mutex
	n int
}

func key() string {
	keys.Lock()
	defer keys.Unlock()
	keys.n++
	return fmt.Sprint("key-", keys.n)
}

// issue takes the materials of a table, and says of which lots.
func (f *factory) issues(path, legs, paint, lot string) url.Values {
	return url.Values{"idempotency_key": {key()}, "line_product_id": {fmt.Sprint(f.leg), fmt.Sprint(f.paint)}, "line_quantity": {legs, paint}, "line_lot": {"", lot}}
}

// TestATableFromItsRecipeToTheClosedOrder uses nothing but the pages, in the smallest profile and in the largest.
func TestATableFromItsRecipeToTheClosedOrder(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newFactory(t, profile)
			require.Contains(t, f.page(f.c, "/mrp/dispatch"), "A product can be made once its recipe is approved")
			f.setUp()
			recipes := fmt.Sprintf("/mrp/boms?product_id=%d", f.table)
			require.Contains(t, f.page(f.c, recipes), f.label(f.paint))
			require.Contains(t, f.page(f.c, "/mrp/boms"), "A draft waits for approval")
			f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {"3"}, "warehouse_id": {fmt.Sprint(f.store)}}, "This product has no approved recipe")
			f.approve("v1")
			f.receives(f.leg, "", 0, 20, 50)
			f.receives(f.paint, "OLD", 5, 1, 10)
			f.receives(f.paint, "NEW", 90, 1, 30)

			// Three of 0.1 each make 0.3: numbers with decimals are compared as such.
			f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {"0.3"}, "warehouse_id": {fmt.Sprint(f.store)}, "planned_due": {"2020-01-01"}, "planned_start": {"2020-01-02"}}, "The due date cannot be before the first day")
			order, path := f.order("0.3")
			require.Contains(t, f.page(f.reader, path+"/dispatch"), "Left here")
			require.NotContains(t, f.page(f.reader, path+"/dispatch"), "Issue the material", "somebody who may only look")
			require.Equal(t, http.StatusForbidden, f.reader.do(http.MethodPost, path+"/complete", url.Values{"quantity": {"0.1"}}, nil).Code)
			require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, "/mrp/boms", nil, nil).Code)
			require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, path+"/complete", url.Values{"close": {"true"}}, nil).Code, "closing decides about material")
			for _, address := range []string{path + "/dispatch", path + "/wip"} {
				require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodGet, address, nil, nil).Code)
			}
			require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, path+"/start", nil, nil).Code)
			require.NotContains(t, f.page(f.stranger, "/mrp/dispatch?status=IN_PROGRESS"), f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, order))

			// 6 minutes a piece, half of them good, and half an hour to set up; ten minutes for the paint however many.
			require.Equal(t, "Rakit READY 34, Cat PENDING 10", f.text(`SELECT STRING_AGG(name||' '||status||' '||ROUND(planned_setup_minutes+planned_run_minutes),', ' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order))
			f.tells(f.operator, path+"/complete", url.Values{"quantity": {"0.1"}, "idempotency_key": {key()}}, "more has to be issued to this order first")
			f.tells(f.operator, path+"/materials/issue", f.issues(path, "1", "0.05", "NEW"), "The material was issued")
			require.Equal(t, "19@50 1@50 1.95@20", f.stocked(f.store, f.leg)+" "+f.stocked(f.wip, f.leg)+" "+f.stocked(f.store, f.paint))
			step := func(name string) string {
				return fmt.Sprintf("%s/operations/%d/report", path, f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name=$2`, order, name))
			}
			f.tells(f.operator, step("Cat"), url.Values{"run_minutes": {"1"}}, "waits for the one before it")
			f.tells(f.operator, step("Rakit"), url.Values{"run_minutes": {"33"}, "good_quantity": {"0.3"}, "complete": {"true"}}, "The report was saved")
			f.tells(f.operator, step("Cat"), url.Values{"run_minutes": {"9"}, "complete": {"true"}}, "The report was saved")
			for i := range 3 {
				f.tells(f.operator, path+"/complete", url.Values{"quantity": {"0.1"}, "lot_number": {fmt.Sprint("T", i/2)}, "idempotency_key": {key()}}, "Saved")
			}
			require.Equal(t, "COMPLETED 0.3", f.text(`SELECT status||' '||TRIM_SCALE(completed_qty) FROM mrp_work_orders WHERE id=$1`, order))
			// 0.6 legs of 50 and 0.03 l of paint of 20, for 0.3 tables.
			require.Equal(t, "0.3@102", f.stocked(f.store, f.table))
			require.Equal(t, "0.4@50 0.02@20", f.stocked(f.wip, f.leg)+" "+f.stocked(f.wip, f.paint))
			require.Equal(t, "20.4", f.account(f.wipAccount), "0.4 legs and 0.02 l are still in progress")
			require.Equal(t, "T0 0.2, T1 0.1", f.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),', ' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1`, f.table))

			// What is left goes back, or it was used up.
			f.tells(f.operator, path+"/materials/issue", f.issues(path, "1", "", ""), "orders that are released and not finished")
			f.tells(f.operator, path+"/materials/return", f.issues(path, "0.5", "", ""), "This order does not have that much material")
			f.tells(f.operator, path+"/materials/return", f.issues(path, "0.1", "", ""), "The material went back")
			close := url.Values{"close": {"true"}}
			f.tells(f.c, path+"/complete", close, "Say whether it went back or was used up")
			close.Set("leftover", "used")
			require.Contains(t, f.page(f.c, path+"/dispatch"), "its value is an expense")
			f.tells(f.c, path+"/complete", close, "Saved")
			require.Equal(t, "CLOSED 0 15.4", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order)+" "+f.account(f.wipAccount)+" "+f.account(f.lossAccount))
			require.Equal(t, "0@0 0@0", f.stocked(f.wip, f.leg)+" "+f.stocked(f.wip, f.paint))
			require.Contains(t, f.page(f.c, path+"/dispatch"), "Material used up")
			f.tells(f.c, path+"/complete", close, "This order is closed")

			trace := f.page(f.reader, "/mrp/genealogy?lot=new")
			require.Contains(t, trace, "T0, T1", "the lots that this paint went into")
			require.NotContains(t, f.page(f.reader, "/mrp/genealogy?lot=OLD"), "T0, T1") // a token can contain T0
			require.NotContains(t, f.page(f.stranger, "/mrp/genealogy?lot=NEW"), "T0, T1")
			require.Equal(t, "application/json", f.reader.do(http.MethodGet, "/mrp/genealogy", nil, nil).Header().Get("Content-Type"), "programs that do not say what they accept")

			// An order that made nothing is cancelled.
			_, second := f.order("5")
			f.tells(f.operator, second+"/materials/issue", f.issues(second, "10", "0.5", ""), "The material was issued")
			close.Set("leftover", "returned")
			f.tells(f.c, second+"/complete", close, "Saved")
			require.Equal(t, "CANCELLED 0", f.text(`SELECT status FROM mrp_work_orders WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, f.company)+" "+f.account(f.wipAccount))
			require.Equal(t, "19.1@50 1.95@20", f.stocked(f.store, f.leg)+" "+f.stocked(f.store, f.paint))
			require.Equal(t, "NEW 0.95, OLD 1", f.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),', ' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1 AND warehouse_id=$2`, f.paint, f.store))
			require.Contains(t, f.page(f.c, "/mrp/analytics"), "Bangku kerja")
			require.Contains(t, f.c.do(http.MethodGet, "/mrp/analytics/export.csv?by=workplace", nil, nil).Body.String(), "Bangku kerja,TABLE")
			require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='mrp.work_order.issue' AND actor_id=(SELECT id FROM users WHERE email=$2)`, f.company, f.email("operator")))
		})
	}
}

// TestMaterialBelongsToItsOrder: two orders share the warehouse for work in progress, and one has its own.
func TestMaterialBelongsToItsOrder(t *testing.T) {
	f := newFactory(t, "full")
	center := f.setUp()
	f.approve("v1")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "SOON", 5, 1, 10)
	f.receives(f.paint, "LATE", 90, 1, 10)
	first, one := f.order("2")
	_, two := f.order("2")
	f.tells(f.c, one+"/materials/issue", f.issues(one, "4", "0.2", "LATE"), "The material was issued")
	f.tells(f.c, two+"/materials/issue", f.issues(two, "4", "0.2", "SOON"), "The material was issued")
	wip := func(lot string) string {
		return f.text(`SELECT COALESCE((SELECT TRIM_SCALE(qty_on_hand)::text FROM inventory_lots WHERE warehouse_id=$1 AND product_id=$2 AND lot_number=$3),'none')`, f.wip, f.paint, lot)
	}
	f.tells(f.c, one+"/complete", url.Values{"quantity": {"1"}, "idempotency_key": {key()}}, "Saved")
	require.Equal(t, "0.1 0.2", wip("LATE")+" "+wip("SOON"), "it uses its own lot, not the one that expires first")
	f.tells(f.c, one+"/materials/return", f.issues(one, "3", "", ""), "This order does not have that much material")
	f.tells(f.c, one+"/materials/return", f.issues(one, "", "0.1", ""), "The material went back")
	require.Equal(t, "0 0.2", wip("LATE")+" "+wip("SOON"))

	// Its workplace gets a warehouse of its own; what is issued from now on goes there, and all of it is used.
	corner := f.warehouse(f.company, "C")
	f.tells(f.c, "/mrp/wip-locations", url.Values{"warehouse_id": {fmt.Sprint(f.store)}, "wip_warehouse_id": {fmt.Sprint(corner)}, "work_center_id": {fmt.Sprint(center)}}, "The warehouse for work in progress was saved")
	f.tells(f.c, one+"/materials/issue", f.issues(one, "1", "0.1", "SOON"), "The material was issued")
	f.exec(`UPDATE mrp_wip_locations SET active=FALSE WHERE company_id=$1`, f.company)
	f.tells(f.c, one+"/materials/issue", f.issues(one, "1", "", ""), "First say on the page of workplaces")
	f.tells(f.c, one+"/materials/return", f.issues(one, "2.5", "", ""), "The material went back")
	require.Equal(t, "RETURN 2, RETURN 0.5", f.text(`SELECT STRING_AGG(movement_type||' '||TRIM_SCALE(quantity),', ' ORDER BY id) FROM mrp_material_movements WHERE work_order_id=$1 AND product_id=$2 AND movement_type='RETURN'`, first, f.leg), "from both places")
	f.tells(f.c, one+"/complete", url.Values{"quantity": {"0.25"}, "idempotency_key": {key()}}, "Saved")
	require.Equal(t, "0.525", f.text(`SELECT TRIM_SCALE(SUM(quantity))::text FROM mrp_production_receipt_costs WHERE wip_warehouse_id=$1`, corner), "half a leg and the paint for a quarter")

	// A key belongs to what it was used for.
	f.exec(`UPDATE mrp_wip_locations SET active=TRUE WHERE company_id=$1`, f.company)
	issue := f.issues(two, "1", "", "")
	f.tells(f.c, two+"/materials/issue", issue, "The material was issued")
	f.tells(f.c, two+"/materials/issue", issue, "The material was issued")
	require.EqualValues(t, 5, f.id(`SELECT SUM(quantity)::bigint FROM mrp_material_movements WHERE work_order_id=$1 AND product_id=$2`, first+1, f.leg), "once")
	issue.Set("line_quantity", "2")
	f.tells(f.c, two+"/materials/issue", issue, "This request has the key of another one")
	receipt := url.Values{"quantity": {"1"}, "idempotency_key": {key()}}
	f.tells(f.c, two+"/complete", receipt, "Saved")
	receipt.Set("quantity", "0.5")
	f.tells(f.c, two+"/complete", receipt, "This request has the key of another one")
	require.Equal(t, "1", f.text(`SELECT TRIM_SCALE(completed_qty)::text FROM mrp_work_orders WHERE id=$1`, first+1))
	f.tells(f.c, two+"/complete", url.Values{"quantity": {"1.5"}, "idempotency_key": {key()}}, "That is more than what is still to be made")
}

// TestRoundingsDoNotAddUp: a third of a piece for each of three goods is one piece.
func TestRoundingsDoNotAddUp(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.exec(`UPDATE mrp_bom_lines SET quantity=0.333333 WHERE component_product_id=$1`, f.paint)
	f.approve("v1")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 9)
	order, path := f.order("3")
	f.tells(f.c, path+"/materials/issue", f.issues(path, "6", "1", ""), "The material was issued")
	for range 3 {
		f.tells(f.c, path+"/complete", url.Values{"quantity": {"1"}, "idempotency_key": {key()}}, "Saved")
	}
	require.Equal(t, "0.3333 0.3334 0.3333", f.text(`SELECT STRING_AGG(TRIM_SCALE(c.quantity)::text,' ' ORDER BY c.id) FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1 AND component_product_id=$2`, order, f.paint))
	require.Equal(t, "0@0", f.stocked(f.wip, f.paint))
	require.Equal(t, "0", f.account(f.wipAccount))
}

// TestARecipeReplacesAnotherOnItsDay: there is always one in force.
func TestARecipeReplacesAnotherOnItsDay(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	day := func(days int) string { return shared.BusinessToday().AddDate(0, 0, days).Format(time.DateOnly) }
	first := f.id(`SELECT id FROM mrp_boms WHERE company_id=$1`, f.company)
	revise := func(version string, days int, legs string) {
		t.Helper()
		f.tells(f.c, fmt.Sprintf("/mrp/boms/%d/revisions", first), url.Values{"version": {version}, "effective_from": {day(days)}, "change_reason": {"because"}, "scrap_pct": {"0"}, "line_product": {f.label(f.leg)}, "line_quantity": {legs}, "line_scrap_pct": {"0"}}, "The revision was saved as a draft")
		f.approve(version)
	}
	recipes := func() string {
		return f.text(`SELECT STRING_AGG(version||' '||revision_status||' '||(effective_from-$2::date)||'..'||COALESCE((effective_to-$2::date)::text,''),', ' ORDER BY version) FROM mrp_boms WHERE company_id=$1`, f.company, shared.BusinessToday())
	}
	revise("v2", 10, "3")
	require.Equal(t, "v1 APPROVED 0..9, v2 APPROVED 10..", recipes())
	revise("v3", 5, "4")
	require.Equal(t, "v1 APPROVED 0..4, v2 APPROVED 10.., v3 APPROVED 5..9", recipes(), "a later one that is approved stays")
	revise("v4", 5, "5")
	require.Equal(t, "v1 APPROVED 0..4, v2 APPROVED 10.., v3 SUPERSEDED 5..5, v4 APPROVED 5..9", recipes(), "for the same day")
	revise("v5", -3, "6")
	require.Equal(t, "v1 SUPERSEDED 0..0, v2 APPROVED 10.., v3 SUPERSEDED 5..5, v4 APPROVED 5..9, v5 APPROVED -3..4", recipes(), "at once")
	page := f.page(f.reader, fmt.Sprintf("/mrp/boms?product_id=%d", f.table))
	require.Equal(t, 1, strings.Count(page, "Berlaku / In force<"))
	require.Equal(t, 2, strings.Count(page, "Approved, not in force yet"))
	require.NotContains(t, page, "Save as a draft")

	// An order gets the recipe of the day on which it starts, also when that changed since it was a draft.
	legs := func(starts int) string {
		t.Helper()
		f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {"1"}, "warehouse_id": {fmt.Sprint(f.store)}, "planned_start": {day(starts)}}, "The production order was created")
		return f.text(`SELECT TRIM_SCALE(l.quantity)||' '||o.id FROM mrp_work_orders o JOIN mrp_bom_lines l ON l.bom_id=o.bom_id WHERE o.company_id=$1 ORDER BY o.id DESC LIMIT 1`, f.company)
	}
	var id int64
	_, err := fmt.Sscanf(legs(0), "6 %d", &id)
	require.NoError(t, err)
	_, err = fmt.Sscanf(legs(12), "3 %d", &id)
	require.NoError(t, err)
	f.exec(`UPDATE mrp_work_orders SET planned_start_date=$2 WHERE id=$1`, id, day(6))
	require.Contains(t, f.page(f.c, fmt.Sprintf("/mrp/work-orders/%d/dispatch", id)), ">v4<")
	f.tells(f.c, fmt.Sprintf("/mrp/work-orders/%d/release", id), nil, "The production order was released")
	require.Equal(t, "v4", f.text(`SELECT version FROM mrp_boms WHERE id=(SELECT bom_id FROM mrp_work_orders WHERE id=$1)`, id))

	for _, change := range []string{
		`UPDATE mrp_boms SET scrap_pct=5 WHERE version='v2' AND company_id=$1`, `UPDATE mrp_boms SET effective_to=NULL WHERE version='v4' AND company_id=$1`, `UPDATE mrp_boms SET change_reason='x' WHERE version='v3' AND company_id=$1`,
		`UPDATE mrp_bom_lines SET quantity=1 WHERE bom_id IN (SELECT id FROM mrp_boms WHERE version='v3' AND company_id=$1)`,
	} {
		_, err := f.pool.Exec(t.Context(), change, f.company)
		require.ErrorContains(t, err, "immutable", change)
	}
}

// relayQuality does what the worker does with events for quality.
func (f *factory) relayQuality() {
	f.t.Helper()
	quiet := slog.New(slog.DiscardHandler)
	dispatcher := outbox.NewDispatcher(f.pool, outbox.NewRepository(f.pool), quiet)
	qms.RegisterOutboxHandlers(dispatcher, qms.NewService(qms.NewRepository(f.pool)), f.boss, quiet)
	require.NoError(f.t, dispatcher.ProcessPending(f.t.Context(), 1000))
}

// newPlanner is a factory whose rules are set: tables are made, legs and paint are bought.
func newPlanner(t *testing.T, profile string) *factory {
	f := newFactory(t, profile)
	f.setUp()
	f.approve("v1")
	for product, how := range map[int64][]string{f.table: {"MAKE", "3"}, f.leg: {"BUY", "5"}, f.paint: {"BUY", "0"}} {
		f.tells(f.c, "/mrp/planning-policies", url.Values{"product": {f.label(product)}, "warehouse_id": {fmt.Sprint(f.store)}, "order_type": {how[0]}, "lead_days": {how[1]}, "safety_stock": {"0"}, "lot_sizing": {"LOT_FOR_LOT"}, "lot_quantity": {"0"}}, "The rule was saved")
	}
	return f
}

func (f *factory) plans() (orders, findings string) {
	f.t.Helper()
	f.tells(f.c, "/mrp/planning-runs", nil, "Planning is done")
	return f.text(`SELECT COALESCE(STRING_AGG(p.name||' '||TRIM_SCALE(r.quantity)||' in '||(r.due_date-$2::date),', ' ORDER BY p.name DESC,r.id),'') FROM mrp_planning_recommendations r JOIN products p ON p.id=r.product_id WHERE r.run_id=(SELECT MAX(id) FROM mrp_planning_runs WHERE company_id=$1) AND r.status='PLANNED'`, f.company, shared.BusinessToday()),
		f.text(`SELECT COALESCE(STRING_AGG(p.name||' '||(e.explanation->>'reason')||' '||(e.explanation->>'quantity'),', ' ORDER BY p.name DESC,e.explanation->>'reason'),'') FROM mrp_exceptions e JOIN products p ON p.id=e.product_id WHERE e.company_id=$1 AND e.status IN ('OPEN','ASSIGNED')`, f.company)
}

func (f *factory) sells(quantity float64, days int) (order, line int64) {
	customer := f.id(`INSERT INTO customers(company_id,code,name,created_by) VALUES($1,$2,'Toko',$3) RETURNING id`, f.company, key(), f.boss)
	order = f.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,expected_delivery_date,status,created_by) VALUES($1,$2,$3,CURRENT_DATE,$4,'CONFIRMED',$5) RETURNING id`, "SO-"+key()+f.suffix, f.company, customer, shared.BusinessToday().AddDate(0, 0, days), f.boss)
	line = f.id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,$3,'PCS',1,1,1,$4) RETURNING id`, order, f.table, quantity, f.store)
	return order, line
}

// buys is a purchase order that is to come some days from now.
func (f *factory) buys(product int64, quantity float64, days any, status string) int64 {
	order := f.id(`INSERT INTO pos(number,supplier_id,status,currency,company_id,expected_warehouse_id,expected_date) VALUES($1,(SELECT MIN(id) FROM suppliers WHERE company_id=$2),$3,'IDR',$2,$4,$5) RETURNING id`, "PO-"+key()+f.suffix, f.company, status, f.store, days)
	f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3,5)`, order, product, quantity)
	return order
}

// TestPlanningCountsEverythingOnce goes from a sales order to the documents that planning makes, and plans again.
func TestPlanningCountsEverythingOnce(t *testing.T) {
	f := newPlanner(t, "v0.10-core")
	in := func(days int) time.Time { return shared.BusinessToday().AddDate(0, 0, days) }
	order, line := f.sells(10, 20)
	f.receives(f.table, "", 0, 4, 100)
	f.receives(f.leg, "", 0, 3, 10)
	orders, findings := f.plans()
	require.Equal(t, "TABLE 6 in 20, PAINT 0.6 in 17, LEG 9 in 17", orders, "components of the six that are not there")
	require.Empty(t, findings)

	// Four of them leave with a delivery that has not arrived.
	delivery := f.id(`INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,created_by,status) SELECT $1,company_id,id,$2,customer_id,CURRENT_DATE,created_by,'CONFIRMED' FROM sales_orders WHERE id=$3 RETURNING id`, "DO-"+f.suffix, f.store, order)
	f.exec(`INSERT INTO delivery_order_lines(delivery_order_id,sales_order_line_id,product_id,quantity_to_deliver,uom,unit_price) VALUES($1,$2,$3,4,'PCS',1)`, delivery, line, f.table)
	f.exec(`UPDATE inventory_balances SET qty=0 WHERE product_id=$1 AND warehouse_id=$2`, f.table, f.store)
	orders, _ = f.plans()
	require.Equal(t, "TABLE 6 in 20, PAINT 0.6 in 17, LEG 9 in 17", orders, "they are not needed twice")

	// What is firmed counts in the next run, first as a draft and a request, then as orders.
	firm := func(name string) {
		t.Helper()
		id := f.id(`SELECT r.id FROM mrp_planning_recommendations r JOIN mrp_planning_runs x ON x.id=r.run_id JOIN products p ON p.id=r.product_id WHERE x.company_id=$1 AND r.status='PLANNED' AND p.name=$2`, f.company, name)
		require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, fmt.Sprintf("/mrp/planning-recommendations/%d/firm", id), nil, nil).Code)
		f.tells(f.c, fmt.Sprintf("/mrp/planning-recommendations/%d/firm", id), nil, "The order was made as a draft")
	}
	old := f.id(`SELECT MIN(r.id) FROM mrp_planning_recommendations r JOIN mrp_planning_runs x ON x.id=r.run_id WHERE x.company_id=$1`, f.company)
	f.tells(f.c, fmt.Sprintf("/mrp/planning-recommendations/%d/firm", old), nil, "This recommendation is of an earlier run")
	firm("TABLE")
	firm("LEG")
	require.Contains(t, f.page(f.c, "/mrp/exceptions"), shared.BusinessToday().Format("MO-0601-"))
	require.Equal(t, "Suite "+in(17).Format(time.DateOnly), f.text(`SELECT 'Suite '||SPLIT_PART(SPLIT_PART(l.note,', ',2),' ',1) FROM pr_lines l JOIN prs r ON r.id=l.pr_id WHERE r.company_id=$1`, f.company), "the request says when")
	orders, findings = f.plans()
	require.Equal(t, "PAINT 0.6 in 17", orders)
	require.Empty(t, findings)
	request := f.id(`SELECT id FROM prs WHERE company_id=$1`, f.company)
	f.exec(`UPDATE prs SET status='CLOSED' WHERE id=$1`, request)
	bought := f.buys(f.leg, 9, in(18), "APPROVED")
	orders, findings = f.plans()
	require.Equal(t, "PAINT 0.6 in 17", orders)
	require.Equal(t, "LEG LATE_SUPPLY 9", findings, "it comes a day late, and is not bought twice")

	// Partly received; the rest should have come. The planner can leave it out, and take that back.
	receipt := f.id(`INSERT INTO grns(number,company_id,po_id,supplier_id,warehouse_id,status,received_at) SELECT $1,company_id,id,supplier_id,$2,'POSTED',NOW() FROM pos WHERE id=$3 RETURNING id`, "GR-"+f.suffix, f.store, bought)
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,5,5)`, receipt, f.leg)
	f.exec(`UPDATE inventory_balances SET qty=qty+5 WHERE product_id=$1 AND warehouse_id=$2`, f.leg, f.store)
	f.exec(`UPDATE pos SET expected_date=$2 WHERE id=$1`, bought, in(-4))
	orders, findings = f.plans()
	require.Equal(t, "PAINT 0.6 in 17|LEG OVERDUE 4", orders+"|"+findings)
	act := func(action string) {
		t.Helper()
		id := f.id(`SELECT MAX(id) FROM mrp_exceptions WHERE company_id=$1 AND fingerprint LIKE 'planning:OVERDUE:%'`, f.company)
		f.tells(f.c, fmt.Sprintf("/mrp/exceptions/%d/actions", id), url.Values{"action": {action}, "comment": {"lost at sea"}}, "Saved")
	}
	act("leave_out")
	orders, findings = f.plans()
	require.Equal(t, "PAINT 0.6 in 17, LEG 4 in 17|", orders+"|"+findings)
	require.Contains(t, f.page(f.c, "/mrp/exceptions"), "lost at sea")
	act("count")
	orders, findings = f.plans()
	require.Equal(t, "PAINT 0.6 in 17|LEG OVERDUE 4", orders+"|"+findings)
	act("dismiss")
	_, findings = f.plans()
	require.Empty(t, findings, "seen once is enough")

	// What was issued to the order is not needed again.
	table := f.id(`SELECT id FROM mrp_work_orders WHERE company_id=$1`, f.company)
	path := fmt.Sprintf("/mrp/work-orders/%d", table)
	f.tells(f.c, path+"/release", nil, "The production order was released")
	f.tells(f.c, path+"/materials/issue", f.issues(path, "8", "", ""), "The material was issued")
	orders, _ = f.plans()
	require.Equal(t, "PAINT 0.6 in 17", orders)
	f.exec(`UPDATE sales_orders SET status='CANCELLED' WHERE id=$1`, order)
	_, findings = f.plans()
	require.Contains(t, findings, "TABLE NOT_NEEDED 6")
	f.tells(f.c, path+"/complete", url.Values{"close": {"true"}, "leftover": {"returned"}}, "Saved")
	orders, findings = f.plans()
	require.Equal(t, "|LEG NOT_NEEDED 4", orders+"|"+findings, "dismissed as overdue, but new as something that nobody needs")
	require.Contains(t, f.page(f.reader, "/mrp/exceptions"), "Nothing needs this supply any more")
}

// TestPlanningSaysWhatItCannotPlan: requests and orders that must not count, and products without rules.
func TestPlanningSaysWhatItCannotPlan(t *testing.T) {
	f := newPlanner(t, "full")
	f.sells(3, 1)
	service := f.buys(f.leg, 100, nil, "APPROVED")
	f.exec(`UPDATE pos SET is_service=TRUE WHERE id=$1`, service)
	unpriced := f.buys(f.leg, 100, nil, "DRAFT")
	f.exec(`UPDATE po_lines SET price=0 WHERE po_id=$1`, unpriced)
	f.buys(f.leg, 100, nil, "CANCELLED")
	f.exec(`INSERT INTO prs(number,company_id,request_by,status) VALUES($1,$2,$3,'SUBMITTED')`, "PR-"+f.suffix, f.company, f.boss)
	f.exec(`INSERT INTO pr_lines(pr_id,product_id,qty) SELECT id,$1,7 FROM prs WHERE company_id=$2`, f.leg, f.company)
	f.tells(f.c, "/mrp/planning-policies", url.Values{"product_id": {fmt.Sprint(f.paint)}, "warehouse_id": {fmt.Sprint(f.store)}, "order_type": {"BUY"}, "lead_days": {"0"}, "inactive": {"true"}}, "The rule was saved")
	orders, findings := f.plans()
	require.Equal(t, "TABLE 3 in 1, LEG 6 in -2", orders)
	require.Equal(t, "TABLE LATE_ORDER 3, PAINT NO_RULE 0.3, LEG LATE_ORDER 6, LEG NO_WAREHOUSE 7", findings)
	page := f.page(f.c, "/mrp/exceptions")
	for _, text := range []string{"A purchase request without a warehouse does not count", "Nobody has said how to replenish it", "It should have been ordered before today"} {
		require.Contains(t, page, text)
	}

	// An exception about a late order can be settled by ordering.
	late := f.id(`SELECT e.id FROM mrp_exceptions e WHERE e.company_id=$1 AND e.status='OPEN' AND e.product_id=$2 AND e.recommendation_id IS NOT NULL`, f.company, f.table)
	f.tells(f.c, fmt.Sprintf("/mrp/exceptions/%d/actions", late), url.Values{"action": {"cancel"}}, "There is no such action here")
	f.tells(f.c, fmt.Sprintf("/mrp/exceptions/%d/actions", late), url.Values{"action": {"firm"}}, "Saved")
	require.Equal(t, "3", f.text(`SELECT TRIM_SCALE(planned_qty)::text FROM mrp_work_orders WHERE company_id=$1`, f.company))

	// Plans and orders at the same moment: none of them is missed.
	f.exec(`UPDATE mrp_work_orders SET status='CANCELLED' WHERE company_id=$1`, f.company)
	f.plans()
	recommendation := f.id(`SELECT r.id FROM mrp_planning_recommendations r JOIN mrp_planning_runs x ON x.id=r.run_id WHERE x.company_id=$1 AND r.status='PLANNED' AND r.product_id=$2`, f.company, f.table)
	planning := mrp.NewPlanningRunService(f.pool)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _, _ = planning.Run(t.Context(), f.company, f.boss, shared.BusinessToday()) })
	}
	wg.Go(func() { _, _ = planning.FirmRecommendation(t.Context(), f.company, f.boss, recommendation) })
	wg.Wait()
	require.Equal(t, "3", f.text(`SELECT TRIM_SCALE(COALESCE((SELECT SUM(planned_qty) FROM mrp_work_orders WHERE company_id=$1 AND status='DRAFT'),0)+COALESCE((SELECT SUM(r.quantity) FROM mrp_planning_recommendations r JOIN mrp_planning_runs x ON x.id=r.run_id WHERE x.company_id=$1 AND r.product_id=$2 AND r.status='PLANNED'),0))::text`, f.company, f.table), "either ordered or recommended, and once")
}

// TestAScheduleOnThePage: dates for the steps of an order, some of them by hand, and one that is split.
func TestAScheduleOnThePage(t *testing.T) {
	f := newFactory(t, "full")
	center := f.setUp()
	f.approve("v1")
	at := fmt.Sprintf("/mrp/work-centers/%d", center)
	for weekday := range 7 { // nine to five, every day
		f.tells(f.c, at+"/shifts", url.Values{"weekday": {fmt.Sprint(weekday)}, "start": {"09:00"}, "end": {"17:00"}, "capacity_hours": {"8"}}, "The hours were saved")
	}
	f.tells(f.c, at+"/shifts", url.Values{"weekday": {"1"}, "start": {"22:00"}, "end": {"06:00"}, "capacity_hours": {"8"}}, "enter a night shift in two parts")
	day := func(days int) time.Time { return shared.BusinessToday().AddDate(0, 0, days) }
	f.tells(f.c, at+"/calendar-exceptions", url.Values{"date": {day(1).Format(time.DateOnly)}, "type": {"HOLIDAY"}, "capacity_hours": {"0"}, "note": {"Natal"}}, "The special day was saved")
	require.Contains(t, f.page(f.reader, "/mrp/wip-locations/manage"), "Natal")
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/shifts", url.Values{"weekday": {"1"}}, nil).Code)
	order, path := f.order("60") // 30 + 720 minutes and 10
	run := func() string {
		t.Helper()
		f.tells(f.c, "/mrp/scheduling/run", nil, "The schedule was worked out")
		return f.text(`SELECT STRING_AGG(name||' '||COALESCE(((scheduled_start_at AT TIME ZONE 'Asia/Jakarta')::date-$2::date)||TO_CHAR(scheduled_start_at AT TIME ZONE 'Asia/Jakarta',' HH24:MI')||' to '||((scheduled_end_at AT TIME ZONE 'Asia/Jakarta')::date-$2::date)||TO_CHAR(scheduled_end_at AT TIME ZONE 'Asia/Jakarta',' HH24:MI'),'-'),', ' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order, shared.BusinessToday())
	}
	require.Equal(t, "Rakit 0 09:00 to 2 13:30, Cat 2 13:30 to 2 13:40", run(), "tomorrow nobody works")
	id := func(name string) int64 {
		return f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name=$2`, order, name)
	}
	f.exec(`UPDATE mrp_work_orders SET planned_due_date=$2 WHERE id=$1`, order, day(2))
	run()
	require.NotContains(t, f.page(f.c, "/mrp/scheduling"), "Terlambat / Late", "it ends on the day on which it is due")
	f.exec(`UPDATE mrp_work_orders SET planned_due_date=$2 WHERE id=$1`, order, day(1))
	run()
	require.Contains(t, f.page(f.c, "/mrp/scheduling"), "Terlambat / Late")
	require.Contains(t, f.page(f.c, "/mrp/exceptions"), "Its schedule ends after the due date")

	// By hand, and back.
	paint := fmt.Sprintf("/mrp/operations/%d", id("Cat"))
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, paint+"/reschedule", nil, nil).Code)
	f.tells(f.c, paint+"/reschedule", url.Values{"start": {day(5).Format(time.DateOnly) + "T10:00"}, "end": {day(5).Format(time.DateOnly) + "T09:00"}}, "The end has to be after the start")
	f.tells(f.c, paint+"/reschedule", url.Values{"start": {day(5).Format(time.DateOnly) + "T10:00"}, "end": {day(5).Format(time.DateOnly) + "T10:10"}}, "The schedule was saved")
	require.Contains(t, run(), "Cat 5 10:00 to 5 10:10")
	require.Contains(t, f.page(f.c, "/mrp/scheduling"), "By hand")
	f.tells(f.c, paint+"/reschedule", nil, "The schedule was saved")
	require.Contains(t, run(), "Cat 2 13:30")

	// Half of the work goes to a second bench; painting waits for both parts.
	f.tells(f.c, "/mrp/work-centers", url.Values{"code": {"B2"}, "name": {"Bangku dua"}, "capacity_hours_per_day": {"24"}}, "The workplace was saved")
	second := f.id(`SELECT id FROM mrp_work_centers WHERE company_id=$1 AND code='B2'`, f.company)
	f.tells(f.c, fmt.Sprintf("/mrp/operations/%d/split", id("Rakit")), url.Values{"run_minutes": {"720"}}, "have to be fewer than those still to do")
	f.tells(f.c, fmt.Sprintf("/mrp/operations/%d/split", id("Rakit")), url.Values{"run_minutes": {"360"}, "work_center_id": {fmt.Sprint(second)}}, "The step was split")
	require.Regexp(t, `^Rakit 0 09:00 to 0 15:30, Rakit \(split\) \d 08:00 to \d 12:00, Cat `, run())
	report := func(name, want string) {
		t.Helper()
		f.tells(f.operator, fmt.Sprintf("%s/operations/%d/report", path, id(name)), url.Values{"run_minutes": {"5"}, "complete": {"true"}}, want)
	}
	report("Rakit", "The report was saved")
	report("Cat", "waits for the one before it")
	require.Contains(t, run(), "Cat ", "a finished step does not stop the schedule")
	report("Rakit (split)", "The report was saved")
	report("Cat", "The report was saved")
	require.Contains(t, f.page(f.c, "/mrp/scheduling"), "No open steps")
	run()
	require.NotContains(t, f.page(f.c, "/mrp/exceptions"), "Its schedule ends after the due date", "gone with the step")
	f.tells(f.c, "/mrp/work-centers", url.Values{"code": {"B2"}, "name": {"Bangku dua"}, "capacity_hours_per_day": {"24"}, "change": {"true"}}, "The workplace was saved")
	require.Contains(t, f.page(f.c, "/mrp/wip-locations/manage"), "Not in use")
}

// TestPeopleWorkOnOneOrderAtOnce: each step happens once.
func TestPeopleWorkOnOneOrderAtOnce(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P", 90, 10, 10)
	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	executor := mrp.NewProductionExecutor(f.pool, stock)
	order := f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,created_by) SELECT $1,$2,$3,id,$4,10,$5 FROM mrp_boms WHERE company_id=$1 RETURNING id`, f.company, "WO"+f.suffix, f.table, f.store, f.boss)
	atOnce := func(n int, do func(i int) error) (worked int) {
		var wg sync.WaitGroup
		results := make([]error, n)
		for i := range n {
			wg.Go(func() { results[i] = do(i) })
		}
		wg.Wait()
		for _, err := range results {
			if err == nil {
				worked++
			} else {
				require.ErrorIs(t, err, mrp.ErrInvalidState)
			}
		}
		return worked
	}
	require.Equal(t, 1, atOnce(5, func(int) error { _, err := executor.Release(t.Context(), f.company, f.boss, order); return err }))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM mrp_work_order_operations WHERE work_order_id=$1`, order))
	move := func(product int64, quantity float64, key string, back bool) error {
		return executor.MoveMaterial(t.Context(), mrp.MaterialMovementInput{CompanyID: f.company, ActorID: f.boss, WorkOrderID: order, ProductID: product, Quantity: quantity, IdempotencyKey: key, Return: back})
	}
	require.Equal(t, 5, atOnce(5, func(int) error { return move(f.leg, 20, "same", false) }), "the same request, five times")
	require.NoError(t, move(f.paint, 1, "paint", false))
	require.Equal(t, "20@10 1@10", f.stocked(f.wip, f.leg)+" "+f.stocked(f.wip, f.paint))
	require.Equal(t, 2, atOnce(5, func(i int) error { return move(f.leg, 10, fmt.Sprint("back", i), true) }), "twenty went out, so ten come back twice")
	require.NoError(t, move(f.leg, 20, "again", false))
	_, err := executor.Start(t.Context(), f.company, order)
	require.NoError(t, err)

	// Goods arrive while the order is closed: either they are in it, or they are refused.
	var made int
	atOnce(6, func(i int) error {
		if i == 3 {
			_, err := executor.Close(t.Context(), f.company, f.boss, order, mrp.LeftoverReturned)
			return err
		}
		_, err := executor.Complete(t.Context(), mrp.CompletionInput{CompanyID: f.company, ActorID: f.boss, WorkOrderID: order, Quantity: 1, IdempotencyKey: fmt.Sprint("piece", i)})
		return err
	})
	made = int(f.id(`SELECT completed_qty::bigint FROM mrp_work_orders WHERE id=$1`, order))
	require.Equal(t, fmt.Sprintf("%d %d", 100-2*made, made), f.text(`SELECT (SELECT qty::int FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2)||' '||COALESCE((SELECT qty::int FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$3),0)`, f.store, f.leg, f.table))
	require.Contains(t, []string{"CLOSED", "CANCELLED"}, f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order))
	require.Equal(t, "0", f.text(`SELECT TRIM_SCALE(SUM(qty))::text FROM inventory_balances WHERE warehouse_id=$1`, f.wip))
}

// TestPoliciesOfSignatures: who signs is set by whoever gives rights, and shown.
func TestPoliciesOfSignatures(t *testing.T) {
	f := newFactory(t, "full")
	f.user("owner", f.company, "mrp.manage", "permissions.assign")
	owner := f.signIn("owner")
	const page = "/mrp/gates/BOM/status"
	require.Contains(t, f.page(f.reader, page), "No policy")
	require.NotContains(t, f.page(f.c, page), "Change the policy")
	role := f.text(`SELECT name FROM roles ORDER BY id LIMIT 1`)
	form := url.Values{"record_type": {"BOM"}, "active": {"true"}, "requires_signature": {"true"}, "retention_days": {"3650"}}
	require.Equal(t, http.StatusForbidden, f.c.do(http.MethodPost, "/mrp/policies", form, nil).Code)
	f.tells(owner, "/mrp/policies", form, "Choose at least one role that signs")
	form.Set("approver_role", "nobody")
	f.tells(owner, "/mrp/policies", form, "There is no such role")
	form.Set("approver_role", role)
	f.tells(owner, "/mrp/policies", form, "The policy was saved")
	require.Contains(t, f.page(owner, page), "Change the policy")
	form.Del("active")
	f.tells(owner, "/mrp/policies", form, "The policy was saved")
	require.Contains(t, f.page(f.reader, page), "nothing can be signed")
	require.Equal(t, "false {"+role+"} 3650 2", f.text(`SELECT active||' '||REPLACE(approver_roles::text,'"','')||' '||retention_days||' '||(SELECT COUNT(*) FROM mrp_audit_events WHERE company_id=$1 AND event_type='POLICY_CHANGED') FROM mrp_controlled_record_policies WHERE company_id=$1`, f.company))
	require.Equal(t, "{}", f.text(`INSERT INTO mrp_controlled_record_policies(company_id,record_type) VALUES($1,'CAPA') RETURNING approver_roles::text`, f.company), "nobody until somebody says who")

	// Without any role it can only be switched off.
	form.Del("approver_role")
	f.tells(owner, "/mrp/policies", form, "The policy was saved")
	require.Equal(t, "false {}", f.text(`SELECT active||' '||approver_roles::text FROM mrp_controlled_record_policies WHERE company_id=$1 AND record_type='BOM'`, f.company))

	core := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := core.company("A")
	core.user("owner", company, "mrp.manage", "permissions.assign")
	c := core.signIn("owner")
	require.NotContains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "Change the policy", "it cannot save one")
	require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, "/mrp/policies", form, nil).Code)
}

// TestWhatProductionTellsQuality: nothing that was sent is lost.
func TestWhatProductionTellsQuality(t *testing.T) {
	f := newFactory(t, "full")
	f.setUp()
	f.approve("v1")
	order, _ := f.order("5")
	step := f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Cat'`, order)
	send := func(path, body string, want int) {
		t.Helper()
		w := f.c.sendJSON(http.MethodPost, "/mrp/"+path, body)
		require.Equal(t, want, w.Code, w.Body.String())
	}
	send("inspections", fmt.Sprintf(`{"work_order_id":%d,"operation_id":%d,"status":"FAILED","defect_code":"BUBBLES","disposition":"REWORK","result":{"thickness":0.4}}`, order, step), http.StatusAccepted)
	send("inspections", fmt.Sprintf(`{"work_order_id":%d,"status":"MAYBE"}`, order), http.StatusBadRequest)
	send("inspections", fmt.Sprintf(`{"work_order_id":%d}`, f.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,created_by) SELECT company_id,'theirs',$1,1,user_id FROM rbac_user_role_assignments WHERE user_id=(SELECT id FROM users WHERE email=$2) LIMIT 1 RETURNING id`, f.table, f.email("stranger"))), http.StatusBadRequest)
	send("quality-holds", fmt.Sprintf(`{"WorkOrderID":%d,"OperationID":%d,"Reason":"wet"}`, order, step), http.StatusAccepted)
	send("inspection-plans", fmt.Sprintf(`{"ProductID":%d,"Name":"Look at it","Required":true}`, f.table), http.StatusAccepted)
	f.relayQuality()
	require.Equal(t, "HOLD", f.text(`SELECT status FROM qms_inspections WHERE company_id=$1`, f.company))
	about := f.text(`SELECT i.name||'|'||i.description||'|'||r.actual_value||'|'||r.is_conforming FROM qms_inspections i JOIN qms_inspection_results r ON r.inspection_id=i.id WHERE i.company_id=$1`, f.company)
	for _, text := range []string{"Cat", "BUBBLES", "REWORK", `{"thickness":0.4}`, "|FAILED|false"} {
		require.Contains(t, about, text)
	}
	require.Contains(t, f.text(`SELECT STRING_AGG(reason,'; ') FROM qms_holds WHERE company_id=$1`, f.company), "wet (MO-")
	require.Equal(t, "Required", f.text(`SELECT description FROM qms_inspection_plans WHERE company_id=$1`, f.company))
	require.Contains(t, f.page(f.c, fmt.Sprintf("/mrp/work-orders/%d/dispatch", order)), "On hold by quality")
	require.Contains(t, f.page(f.c, "/mrp/dispatch"), "On hold")
	f.tells(f.c, fmt.Sprintf("/mrp/work-orders/%d/operations/%d/report", order, step-1), url.Values{"run_minutes": {"5"}}, "hold")
	require.Contains(t, f.page(f.reader, fmt.Sprintf("/mrp/gates/INSPECTION/status?record_id=%d", f.id(`SELECT id FROM qms_inspections WHERE company_id=$1`, f.company))), "qms:HOLD")
}
