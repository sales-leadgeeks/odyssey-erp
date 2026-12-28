//go:build integration

package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// How inspections end that find less than they were asked about, or nothing at all.

// counts posts a stock take that finds so many fewer.
func (l *laboratory) counts(product int64, fewer float64) {
	l.t.Helper()
	l.n++
	_, err := l.stock.PostAdjustment(l.t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("COUNT-%d-%s", l.n, l.suffix), WarehouseID: l.warehouse, ProductID: product, Qty: -fewer, SkipHoldCheck: true, ActorID: 1})
	require.NoError(l.t, err)
}

func (l *laboratory) last() int64 {
	return l.id(`SELECT MAX(id) FROM qms_inspections WHERE company_id=$1`, l.company)
}

func (l *laboratory) judges(inspection int64, thick, want string) {
	l.t.Helper()
	l.says(l.inspector, fmt.Sprintf("/qms/inspections/%d/results", inspection), l.answers(inspection, thick, ""), want)
}

// TestAFailureHoldsWhatIsThere: an inspection that fails keeps no more than there is of its goods, and so never those of
// another receipt.
func TestAFailureHoldsWhatIsThere(t *testing.T) {
	l := newLaboratory(t, "full")
	state := func(inspection int64) string {
		return l.text(`SELECT CONCAT_WS(' ',i.status,h.status,TRIM_SCALE(h.qty)) FROM qms_inspections i LEFT JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, inspection)
	}
	planned := func(name string) int64 {
		t.Helper()
		product := l.product(l.company, name)
		l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, product), "RECEIPT"), "The plan was saved")
		return product
	}
	receives := func(product int64, quantity, lot string) int64 {
		t.Helper()
		l.receives([3]any{product, quantity, lot})
		return l.last()
	}
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")

	// All of it was sold: nothing is on hold, and what comes next can leave.
	gone := planned("GONE")
	first := receives(gone, "100", "")
	require.True(t, l.leaves(gone, "", 100))
	l.judges(first, "11", "none of its goods are left in that warehouse, so nothing is on hold")
	require.Equal(t, "FAILED", state(first))
	require.Zero(t, l.id(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1`, l.company))
	require.Contains(t, l.shows(l.inspector, "/qms/inspections?status=FAILED"), "GONE")
	l.judges(receives(gone, "100", ""), "10", "Inspection passed")
	require.True(t, l.leaves(gone, "", 100))

	// Part of it was sold, with and without a lot.
	part, tracked := planned("PART"), planned("LOT")
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, tracked)
	first, second := receives(part, "100", ""), receives(tracked, "50", "L1")
	require.True(t, l.leaves(part, "", 70))
	require.True(t, l.leaves(tracked, "L1", 45))
	l.judges(first, "11", "its goods are on hold")
	l.judges(second, "11", "its goods are on hold")
	require.Equal(t, "HOLD ACTIVE 30, HOLD ACTIVE 5", state(first)+", "+state(second))
	require.Contains(t, l.shows(l.inspector, fmt.Sprintf("/qms/inspections/%d", first)), "<strong>30 ")
	l.judges(receives(part, "50", ""), "10", "Inspection passed")
	require.False(t, l.leaves(part, "", 51))
	require.True(t, l.leaves(part, "", 50))
	require.False(t, l.leaves(part, "", 1))

	// Two that fail do not count the same goods twice, but one on hold by its receipt is the same goods.
	both := planned("BOTH")
	first, second = receives(both, "100", ""), receives(both, "100", "")
	require.True(t, l.leaves(both, "", 50))
	l.judges(first, "11", "its goods are on hold")
	l.judges(second, "11", "its goods are on hold")
	require.Equal(t, "HOLD ACTIVE 100, HOLD ACTIVE 50", state(first)+", "+state(second))
	named := planned("NAMED")
	receipt := l.receives([3]any{named, "20", ""})
	l.says(l.planner, "/qms/holds", url.Values{"document": {l.text(`SELECT number FROM grns WHERE id=$1`, receipt)}, "reason": {"x"}}, "The goods are on hold")
	first = l.last()
	l.judges(first, "11", "its goods are on hold")
	require.Equal(t, "HOLD ACTIVE 20", state(first))

	// While goods wait, a stock take finds fewer: the hold is on those, and ends when there are none.
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"HOLD"}}, "Saved")
	short := planned("SHORT")
	first, second = receives(short, "100", ""), receives(short, "10", "")
	l.counts(short, 45)
	require.Equal(t, "PLANNED ACTIVE 65, PLANNED ACTIVE 0", state(first)+", "+state(second), "of the oldest first")
	l.judges(receives(short, "40", ""), "10", "Inspection passed")
	require.False(t, l.leaves(short, "", 41))
	require.True(t, l.leaves(short, "", 40))
	l.judges(first, "11", "its goods are on hold")
	l.judges(second, "11", "a count did not find its goods")
	require.Equal(t, "HOLD ACTIVE 65, HOLD ACTIVE 0", state(first)+", "+state(second))
	l.counts(short, 65)
	require.Equal(t, "HOLD ACTIVE 0", state(first))
	l.judges(receives(short, "5", ""), "10", "Inspection passed")
	require.True(t, l.leaves(short, "", 5))
	require.Equal(t, "count 3", l.text(`SELECT STRING_AGG(action||' '||n,', ' ORDER BY action) FROM (SELECT action,COUNT(*) n FROM audit_logs WHERE entity='qms_hold' AND actor_id=1 AND company_id=$1 GROUP BY 1) x WHERE action<>'create'`, l.company))

	// Somebody counts, somebody sells, and the inspector writes, all at once.
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	for round := range 6 {
		first = receives(short, "10", "")
		answers, wrong := l.answers(first, "11", ""), make([]error, 2)
		var all sync.WaitGroup
		all.Go(func() {
			if w := l.inspector.do(http.MethodPost, fmt.Sprintf("/qms/inspections/%d/results", first), answers, nil); w.Code != http.StatusSeeOther {
				wrong[0] = errors.New(w.Body.String())
			}
		})
		all.Go(func() {
			_, wrong[1] = l.stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("RACE-%d-%s", round, l.suffix), WarehouseID: l.warehouse, ProductID: short, Qty: -4, SkipHoldCheck: round%2 == 0, ActorID: 1})
			if errors.Is(wrong[1], inventory.ErrQualityHold) {
				wrong[1] = nil
			}
		})
		all.Wait()
		require.NoError(t, errors.Join(wrong...))
		require.Equal(t, "true", l.text(`SELECT (SUM(h.qty)=(SELECT b.qty FROM inventory_balances b WHERE b.product_id=$1 AND b.warehouse_id=$2))::text FROM qms_holds h WHERE h.product_id=$1 AND h.status='ACTIVE'`, short, l.warehouse), "all that is there has failed")
	}
}

// TestWhoeverInspectedADocumentDoesNotLetItGo: also when the inspection names a receipt or an order by its number, and not
// for an administrator either.
func TestWhoeverInspectedADocumentDoesNotLetItGo(t *testing.T) {
	l := newLaboratory(t, "full")
	wire := l.product(l.company, "WIRE")
	_, boss := l.everything("boss", l.company)
	_, colleague := l.everything("colleague", l.company)
	l.exec(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,status,created_by) VALUES($1,$2,$3,5,'IN_PROGRESS',1)`, l.company, "WO-"+l.suffix, wire)
	receipt := l.receives([3]any{wire, "9", ""})
	for module, document := range map[string]string{"GRN": l.text(`SELECT number FROM grns WHERE id=$1`, receipt), "WORK_ORDER": "WO-" + l.suffix} {
		l.says(boss, "/qms/inspections", url.Values{"reference_module": {module}, "reference": {document}, "name": {"Cek"}}, "Inspection planned")
		inspection := l.last()
		at := fmt.Sprintf("/qms/inspections/%d", inspection)
		l.says(boss, at+"/results", url.Values{"characteristic_name[]": {"Karat"}, "expected_value[]": {"tidak"}, "actual_value[]": {"ya"}, "is_conforming[]": {"false"}, "notes[]": {""}}, "Inspection failed")
		hold := l.id(`SELECT hold_id FROM qms_inspections WHERE id=$1 AND status='HOLD'`, inspection)
		paths := []string{fmt.Sprintf("/qms/holds/%d/release", hold)}
		if module == "WORK_ORDER" {
			paths = append(paths, fmt.Sprintf("/mrp/quality-holds/%d/release", hold))
		}
		for _, path := range paths {
			l.says(boss, path, nil, "Whoever inspected these goods, or withdrew the inspection, does not let them go")
		}
		require.Equal(t, "ACTIVE", l.text(`SELECT status FROM qms_holds WHERE id=$1`, hold))
		require.Contains(t, l.shows(colleague, "/qms/holds"), at)
		l.says(colleague, paths[0], nil, "released")
		require.Equal(t, "CLOSED RELEASED", l.text(`SELECT i.status||' '||h.status FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, inspection))
	}
	require.True(t, l.leaves(wire, "", 9))
	require.EqualValues(t, 2, l.id(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1 AND source_type='INSPECTION'`, l.company))
}

// TestAnInspectionOfNothingIsWithdrawn: whoever inspects ends one that there is nothing left for, and says why. One that
// keeps goods on hold is made.
func TestAnInspectionOfNothingIsWithdrawn(t *testing.T) {
	l := newLaboratory(t, "full")
	wire := l.product(l.company, "WIRE")
	l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, wire), "RECEIPT"), "The plan was saved")
	l.receives([3]any{wire, "10", ""})
	held := l.last()
	at := func(inspection int64) string { return fmt.Sprintf("/qms/inspections/%d", inspection) }
	why := url.Values{"reason": {"Dijual / sold"}}
	require.NotContains(t, l.shows(l.inspector, at(held)), at(held)+"/withdraw")
	l.says(l.inspector, at(held)+"/withdraw", why, "Its goods are on hold for this inspection")
	require.False(t, l.leaves(wire, "", 1))

	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	l.receives([3]any{wire, "5", ""})
	sold := l.last()
	require.True(t, l.leaves(wire, "", 5))
	require.Contains(t, l.shows(l.inspector, at(sold)), at(sold)+"/withdraw")
	require.NotContains(t, l.shows(l.visitor, at(sold)), at(sold)+"/withdraw")
	require.Equal(t, http.StatusForbidden, l.visitor.do(http.MethodPost, at(sold)+"/withdraw", why, nil).Code)
	require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodPost, at(sold)+"/withdraw", why, nil).Code)
	l.says(l.inspector, at(sold)+"/withdraw", url.Values{"reason": {" "}}, "Write the reason")
	l.atOnce("inspector", at(sold)+"/withdraw", why)
	require.Equal(t, "CANCELLED Dijual/sold", l.text(`SELECT status||' '||withdrawn_because FROM qms_inspections WHERE id=$1`, sold))
	require.EqualValues(t, 1, l.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='qms_inspection' AND action='withdraw' AND entity_id=$1::text AND meta->>'reason'='Dijual/sold'`, fmt.Sprint(sold)))
	page := l.shows(l.inspector, at(sold))
	require.Contains(t, page, "Dijual/sold")
	require.NotContains(t, page, at(sold)+"/results")
	require.Contains(t, l.inspector.do(http.MethodPost, at(sold)+"/results", l.answers(sold, "10", ""), nil).Body.String(), "Results can only be recorded on a planned")
	require.Contains(t, l.shows(l.inspector, "/qms/inspections?status=CANCELLED"), at(sold)+`"`)
	require.NotContains(t, l.shows(l.inspector, "/qms/inspections?status=PLANNED"), at(sold)+`"`)
}

// TestAStepThatIsNotInspectedAnyMore: a wrong report is taken back while its inspection waits, and with the pieces or the
// order the inspection goes. Goods that were accepted before are not on hold for it.
func TestAStepThatIsNotInspectedAnyMore(t *testing.T) {
	f := newBooks(t, "")
	f.user("quality", f.company, "qms.specification.manage", "qms.specification.view", "qms.inspection.view", "qms.inspection.execute", "qms.admin")
	c := f.signIn("quality")
	first := f.text(`SELECT MIN(o.sequence)::text FROM mrp_routing_operations o JOIN mrp_routings r ON r.id=o.routing_id WHERE r.company_id=$1`, f.company)
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P1", 90, 10, 10)
	order, path := f.order("4")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	stock.SetHoldChecker(qms.NewService(qms.NewRepository(f.pool)))
	leaves := func(qty float64) error {
		_, err := stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: key() + f.suffix, WarehouseID: f.store, ProductID: f.table, Qty: -qty, ActorID: f.boss})
		return err
	}
	f.takes(path, "2") // before anybody wanted an inspection of the step
	plan := thickness(f.text(`SELECT sku FROM products WHERE id=$1`, f.table), "PRODUCTION")
	plan.Set("step", first)
	f.tells(c, "/qms/plans", plan, "The plan was saved")

	state := func() string {
		return f.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',TRIM_SCALE(i.quantity),TRIM_SCALE(i.sample),i.status,h.status),', ' ORDER BY i.id),'none') FROM qms_inspections i LEFT JOIN qms_holds h ON h.id=i.hold_id WHERE i.company_id=$1`, f.company)
	}
	report := func(good string) string {
		return fmt.Sprintf("%s/reports/%d/take-back", path, f.id(`SELECT MAX(id) FROM mrp_operation_reports WHERE work_order_id=$1 AND good_quantity=$2::numeric AND reversed_at IS NULL`, order, good))
	}
	why := url.Values{"reason": {"salah"}}
	f.reports(order, "Rakit", "5", "3", "0", false)
	f.reports(order, "Rakit", "5", "1", "0", true)
	require.Equal(t, "4 1 PLANNED ACTIVE", state())
	require.NoError(t, leaves(1), "accepted before")

	// A report less, and then the one that finished the step.
	require.Contains(t, f.page(f.operator, path+"/dispatch"), report("3"))
	f.tells(f.operator, report("3"), why, "The report was taken back")
	require.Equal(t, "1 1 PLANNED ACTIVE", state())
	f.tells(f.operator, report("1"), why, "The report was taken back")
	require.Equal(t, "1 1 CANCELLED RELEASED", state())
	require.Contains(t, f.page(c, fmt.Sprintf("/qms/inspections/%d", f.id(`SELECT MAX(id) FROM qms_inspections WHERE company_id=$1`, f.company))), "The report on its step was taken back")

	// Finished with pieces that all turn out to be reported by mistake.
	f.reports(order, "Rakit", "5", "2", "0", false)
	f.reports(order, "Rakit", "5", "0", "0", true)
	require.Equal(t, "1 1 CANCELLED RELEASED, 2 1 PLANNED ACTIVE", state())
	f.tells(f.operator, report("2"), why, "The report was taken back")
	require.Equal(t, "1 1 CANCELLED RELEASED, 2 1 CANCELLED RELEASED", state())
	f.tells(f.operator, report("0"), why, "The report was taken back")

	// One that failed keeps its report, and holds what came after it was asked for, which without a hold is possible.
	f.tells(c, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	f.reports(order, "Rakit", "5", "4", "0", true)
	f.takes(path, "1")
	l := &laboratory{purchasing: &purchasing{httpSuite: f.httpSuite, company: f.company}}
	f.tells(c, fmt.Sprintf("/qms/inspections/%d/results", l.last()), l.answers(l.last(), "11", ""), "Inspection failed")
	f.tells(f.operator, report("4"), why, "The inspection failed: Tebal")
	require.NotContains(t, f.page(f.operator, path+"/dispatch"), report("4"))
	require.ErrorIs(t, leaves(2), inventory.ErrQualityHold)
	require.NoError(t, leaves(1))

	// An order that is closed while its step waits.
	f.tells(c, "/qms/plans/rule", url.Values{"rule": {"HOLD"}}, "Saved")
	order, path = f.order("4")
	f.tells(f.c, path+"/start", nil, "")
	f.reports(order, "Rakit", "5", "4", "0", true)
	require.Contains(t, state(), "4 1 PLANNED ACTIVE")
	f.closes(path, "")
	require.NotContains(t, state(), "PLANNED")
	require.Contains(t, f.page(c, fmt.Sprintf("/qms/inspections/%d", l.last())), "Its production order was closed")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM qms_holds WHERE reference_id=$1 AND reference_module='WORK_ORDER' AND status='ACTIVE'`, order))
}

// document posts a stock take or an adjustment with one line, as somebody does on the page, and returns its status.
func (l *laboratory) document(c *sweepClient, kind string, warehouse int64, line url.Values) string {
	l.t.Helper()
	page := "/inventory/" + kind
	at := c.do(http.MethodPost, page, url.Values{"warehouse_id": {fmt.Sprint(warehouse)}, "taken_at": {shared.BusinessToday().Format(time.DateOnly)}}, nil).Header().Get("Location")
	require.Regexp(l.t, page+`/\d+`, at)
	l.shows(c, at) // which takes away what it says about the document
	c.tell(at+"/lines", line)
	c.tell(at+"/post", nil)
	id, table := at[strings.LastIndex(at, "/")+1:], "inventory_"+strings.ReplaceAll(kind, "-", "_")
	require.Equal(l.t, "1", l.text(`SELECT COUNT(*)::text FROM `+strings.TrimSuffix(table, "s")+`_lines WHERE `+strings.TrimSuffix(strings.TrimPrefix(table, "inventory_"), "s")+`_id=$1::bigint`, id))
	return l.text(`SELECT status FROM `+table+` WHERE id=$1::bigint`, id)
}

// TestACountDoesNotLetGoodsGo: somebody with every right, who inspected goods that failed, counts them away and finds them
// again. They stay until somebody else lets them go, wherever they turn up.
func TestACountDoesNotLetGoodsGo(t *testing.T) {
	l := newLaboratory(t, "full")
	_, alone := l.everything("alone", l.company)
	_, colleague := l.everything("colleague", l.company)
	shop := l.httpSuite.warehouse(l.company, "SHOP")
	l.inspector = alone
	for key, kind := range map[string]string{"inventory.adjustment.inventory": "ASSET", "inventory.adjustment.gain": "REVENUE", "inventory.adjustment.loss": "EXPENSE"} {
		account := l.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite',$2) RETURNING id`, kind[:2]+l.suffix[8:], kind)
		l.mapping("INVENTORY", key, account)
	}
	counts := func(product, warehouse int64, physical string) {
		t.Helper()
		require.Equal(t, "POSTED", l.document(alone, "stock-takes", warehouse, url.Values{"product_id": {fmt.Sprint(product)}, "physical_qty": {physical}, "unit_cost": {"1000"}}))
		require.Equal(t, physical, l.text(`SELECT TRIM_SCALE(qty)::text FROM inventory_balances WHERE product_id=$1 AND warehouse_id=$2`, product, warehouse))
	}
	adjusts := func(product, warehouse int64, quantity, lot, want string) {
		t.Helper()
		require.Equal(t, want, l.document(alone, "adjustments", warehouse, url.Values{"product_id": {fmt.Sprint(product)}, "qty": {quantity}, "unit_cost": {"1000"}, "lot_number": {lot}}))
	}
	const posted, stays = "POSTED", "DRAFT"
	fails := func(name string, tracked bool, lot string) (product, inspection int64) {
		t.Helper()
		product = l.product(l.company, name)
		l.exec(`UPDATE products SET track_batch=$2 WHERE id=$1`, product, tracked)
		l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, product), "RECEIPT"), "The plan was saved")
		l.receives([3]any{product, "14", lot})
		inspection = l.last()
		l.judges(inspection, "11", "Inspection failed")
		return product, inspection
	}
	held := func(product int64) string {
		return l.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',w.name,b.lot_number,TRIM_SCALE(h.qty),'missing '||TRIM_SCALE(h.counted_off)),', ' ORDER BY h.id),'none') FROM qms_holds h JOIN warehouses w ON w.id=h.warehouse_id LEFT JOIN inventory_lots b ON b.id=h.lot_id WHERE h.product_id=$1 AND h.status='ACTIVE' AND h.company_id=$2`, product, l.company)
	}
	home, other := l.text(`SELECT name FROM warehouses WHERE id=$1`, l.warehouse), l.text(`SELECT name FROM warehouses WHERE id=$1`, shop)
	uses := func(c *sweepClient, inspection int64, lot, quantity, want string) {
		t.Helper()
		l.says(c, fmt.Sprintf("/qms/inspections/%d/decide", inspection), l.decision(inspection, lot, "USE_AS_IS", quantity), want)
	}
	release := func(c *sweepClient, inspection int64, want string) {
		t.Helper()
		l.says(c, fmt.Sprintf("/qms/holds/%d/release", l.id(`SELECT hold_id FROM qms_inspections WHERE id=$1`, inspection)), nil, want)
	}

	// Without lots: counted away, found in parts, and more than there were.
	plain, inspection := fails("PLAIN", false, "")
	counts(plain, l.warehouse, "0")
	require.Equal(t, home+" 0 missing 14", held(plain))
	require.Contains(t, l.shows(alone, fmt.Sprintf("/qms/inspections/%d", inspection)), "were not found by a count")
	require.Contains(t, l.shows(alone, "/qms/holds"), "Not found by a count")
	l.receives([3]any{plain, "5", ""})
	l.judges(l.last(), "10", "Inspection passed")
	adjusts(plain, l.warehouse, "-5", "", posted) // those of another receipt are free
	counts(plain, l.warehouse, "10")
	require.Equal(t, home+" 10 missing 4", held(plain))
	adjusts(plain, l.warehouse, "-1", "", stays)
	counts(plain, l.warehouse, "20")
	require.Equal(t, home+" 14 missing 0", held(plain))
	adjusts(plain, l.warehouse, "-7", "", stays)
	adjusts(plain, l.warehouse, "-6", "", posted)
	uses(alone, inspection, "", "14", "Whoever inspected these goods, or withdrew the inspection, does not let them go")
	uses(colleague, inspection, "", "14", "The decision was carried out")
	adjusts(plain, l.warehouse, "-14", "", posted)

	// Found by an adjustment, and in another warehouse: a part of the hold is there, and goes with it.
	moved, inspection := fails("MOVED", false, "")
	counts(moved, l.warehouse, "0")
	adjusts(moved, l.warehouse, "4", "", posted)
	counts(moved, shop, "13")
	require.Equal(t, home+" 4 missing 0, "+other+" 10 missing 0", held(moved))
	adjusts(moved, shop, "-4", "", stays)
	adjusts(moved, shop, "-3", "", posted)
	counts(moved, shop, "2")
	require.Equal(t, home+" 4 missing 8, "+other+" 2 missing 0", held(moved))
	counts(moved, shop, "4")
	part := l.id(`SELECT MAX(id) FROM qms_holds WHERE product_id=$1`, moved)
	l.says(colleague, fmt.Sprintf("/qms/holds/%d/release", part), nil, "These goods failed their inspection")
	uses(colleague, inspection, other, "4", "The decision was carried out")
	require.Equal(t, home+" 4 missing 6, "+other+" 0 missing 0", held(moved))
	uses(colleague, inspection, home, "4", "The decision was carried out")
	require.Equal(t, home+" 0 missing 6, "+other+" 0 missing 0", held(moved), "those that nobody has found")
	missing := fmt.Sprintf("/qms/inspections/%d/not-found", inspection)
	l.says(alone, missing, url.Values{"reason": {"Hilang"}}, "Whoever inspected these goods, or withdrew the inspection, does not let them go")
	l.says(colleague, missing, url.Values{"reason": {" "}}, "Write the reason")
	require.Contains(t, l.shows(colleague, fmt.Sprintf("/qms/inspections/%d", inspection)), missing)
	journals := `SELECT COUNT(*)::text FROM journal_entries WHERE company_id=$1`
	before := l.text(journals, l.company)
	l.says(colleague, missing, url.Values{"reason": {"Hilang"}}, "Nobody waits for those goods any more")
	require.Equal(t, before, l.text(journals, l.company), "the count has written them off")
	require.Equal(t, "none", held(moved))
	require.Equal(t, "CLOSED", l.text(`SELECT status FROM qms_inspections WHERE id=$1`, inspection))
	adjusts(moved, shop, "-4", "", posted)

	// Of a lot: found without it, and then counted into a lot of another name.
	lots, _ := fails("LOTS", true, "L1")
	counts(lots, l.warehouse, "0")
	counts(lots, l.warehouse, "14")
	require.Equal(t, home+" L1 0 missing 0, "+home+" 14 missing 0", held(lots))
	adjusts(lots, l.warehouse, "-1", "", stays)
	adjusts(lots, l.warehouse, "1", "NEW", posted)
	lot := func(name string) int64 {
		return l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number=$2 AND warehouse_id=$3`, lots, name, l.warehouse)
	}
	l.says(alone, fmt.Sprintf("/inventory/lots/%d/count", lot("NEW")), url.Values{"qty": {"15"}}, "The count of the lot was saved")
	adjusts(lots, l.warehouse, "-2", "NEW", stays)
	adjusts(lots, l.warehouse, "-1", "NEW", posted)
	require.Equal(t, home+" L1 0 missing 0, "+home+" 0 missing 0, "+home+" NEW 14 missing 0", held(lots))

	// Goods of another lot have left, and somebody says that they were of this one: those that take their place stay.
	named, _ := fails("NAMED", true, "BAD")
	l.receives([3]any{named, "5", "GOOD"})
	l.judges(l.last(), "10", "Inspection passed")
	adjusts(named, l.warehouse, "-5", "GOOD", posted)
	left := l.id(`SELECT MAX(tx_id) FROM inventory_tx_lines WHERE product_id=$1`, named)
	bad := l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='BAD'`, named)
	l.says(alone, fmt.Sprintf("/inventory/lots/movements/%d", left), url.Values{"lot_id": {fmt.Sprint(bad)}, "lot_qty": {"5"}}, "")
	require.Equal(t, "BAD 9, GOOD 5", l.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),', ' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1`, named))
	adjusts(named, l.warehouse, "-5", "GOOD", stays)
	adjusts(named, l.warehouse, "-1", "", stays)

	// Counted away before the results, with and without a hold.
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	early := l.product(l.company, "EARLY")
	l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, early), "RECEIPT"), "The plan was saved")
	l.receives([3]any{early, "14", ""})
	counts(early, l.warehouse, "0")
	l.judges(l.last(), "11", "a count did not find its goods")
	require.Equal(t, home+" 0 missing 14", held(early))
	counts(early, l.warehouse, "14")
	adjusts(early, l.warehouse, "-14", "", stays)

	// An inspection of nothing is withdrawn, and whoever did that does not let go what is found.
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"HOLD"}}, "Saved")
	l.receives([3]any{early, "6", ""})
	waits := l.last()
	why := url.Values{"reason": {"Hilang"}}
	l.says(alone, fmt.Sprintf("/qms/inspections/%d/withdraw", waits), why, "Its goods are on hold for this inspection")
	counts(early, l.warehouse, "0")
	l.says(alone, fmt.Sprintf("/qms/inspections/%d/withdraw", waits), why, "The inspection was withdrawn")
	counts(early, l.warehouse, "20")
	require.Equal(t, home+" 14 missing 0, "+home+" 6 missing 0", held(early))
	release(alone, waits, "Whoever inspected these goods, or withdrew the inspection, does not let them go")
	release(colleague, waits, "released")
	adjusts(early, l.warehouse, "-6", "", posted)
	adjusts(early, l.warehouse, "-1", "", stays)
	l.says(alone, fmt.Sprintf("/qms/inspections/%d/withdraw", inspection), why, "This inspection has ended already")
}

// TestTwoCountsAtTheSameTime of a product in two warehouses, with goods missing in both: each may find those of the other.
func TestTwoCountsAtTheSameTime(t *testing.T) {
	l := newLaboratory(t, "full")
	shop := l.httpSuite.warehouse(l.company, "SHOP")
	product := l.product(l.company, "TWICE")
	l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, product), "RECEIPT"), "The plan was saved")
	home := l.warehouse
	for _, l.warehouse = range []int64{home, shop} {
		l.receives([3]any{product, "14", ""})
		l.judges(l.last(), "11", "Inspection failed")
	}
	count := func(round int, warehouse int64, change float64) error {
		_, err := l.stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("TWICE-%d-%d-%g-%s", round, warehouse, change, l.suffix), WarehouseID: warehouse, ProductID: product, Qty: change, UnitCost: 1, SkipHoldCheck: true, ActorID: 1})
		return err
	}
	for round := range 25 {
		for _, change := range []float64{-14, 14} {
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i, warehouse := range []int64{home, shop} {
				wg.Go(func() { errs[i] = count(round, warehouse, change) })
			}
			wg.Wait()
			require.NoError(t, errors.Join(errs...), "round %d", round)
		}
		require.Equal(t, "28", l.text(`SELECT TRIM_SCALE(SUM(qty))::text FROM qms_holds WHERE product_id=$1 AND status='ACTIVE'`, product))
	}
}

// TestNobodyReceivesMoreThanWasReported: finished goods do not get past a step that is inspected, whatever somebody reports
// on it or takes back.
func TestNobodyReceivesMoreThanWasReported(t *testing.T) {
	f := newBooks(t, "")
	f.user("quality", f.company, "qms.specification.manage", "qms.specification.view", "qms.inspection.view", "qms.inspection.execute", "qms.admin")
	c := f.signIn("quality")
	l := &laboratory{purchasing: &purchasing{httpSuite: f.httpSuite, company: f.company}, inspector: c}
	plan := thickness(f.text(`SELECT sku FROM products WHERE id=$1`, f.table), "PRODUCTION")
	plan.Set("step", f.text(`SELECT MIN(o.sequence)::text FROM mrp_routing_operations o JOIN mrp_routings r ON r.id=o.routing_id WHERE r.company_id=$1`, f.company))
	f.tells(c, "/qms/plans", plan, "The plan was saved")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P1", 90, 10, 10)
	start := func() (int64, string) {
		order, path := f.order("4")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
		return order, path
	}
	receive := func(path, quantity, want string) {
		t.Helper()
		f.tells(f.operator, path+"/complete", url.Values{"idempotency_key": {key()}, "quantity": {quantity}}, want)
	}

	// Reported, taken back, and reported as finished with nothing good.
	order, path := start()
	f.reports(order, "Rakit", "5", "4", "0", true)
	f.tells(f.operator, fmt.Sprintf("%s/reports/%d/take-back", path, f.id(`SELECT MAX(id) FROM mrp_operation_reports WHERE work_order_id=$1`, order)), url.Values{"reason": {"salah"}}, "The report was taken back")
	f.reports(order, "Rakit", "5", "0", "0", true)
	receive(path, "4", "Only 0 good pieces are reported on step")
	receive(path, "1", "Only 0 good pieces are reported on step")
	// Nothing good from the start.
	order, path = start()
	f.reports(order, "Rakit", "5", "0", "0", true)
	receive(path, "4", "Only 0 good pieces are reported on step")
	require.Zero(t, f.id(`SELECT COALESCE(SUM(completed_qty),0)::bigint FROM mrp_work_orders WHERE company_id=$1`, f.company))
	// Three of four: those that passed, and no more, however often.
	order, path = start()
	f.reports(order, "Rakit", "5", "3", "1", true)
	receive(path, "3", "Waits for its inspection")
	l.judges(l.last(), "10", "Inspection passed")
	receive(path, "4", "Only 3 good pieces are reported on step")
	f.takes(path, "2")
	receive(path, "2", "Only 3 good pieces are reported on step")
	f.takes(path, "1")
	require.Equal(t, "3", f.text(`SELECT TRIM_SCALE(completed_qty)::text FROM mrp_work_orders WHERE id=$1`, order))
}
