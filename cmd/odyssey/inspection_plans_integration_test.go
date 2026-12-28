//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// laboratory is a company that buys goods and inspects them.
type laboratory struct {
	*purchasing
	stock                                 *inventory.Service
	planner, inspector, stranger, visitor *sweepClient
	n                                     int
}

func newLaboratory(t *testing.T, profile string) *laboratory {
	l := &laboratory{purchasing: newPurchasing(t, profile)}
	l.controlAccounts()
	other, _, _ := l.httpSuite.company("B")
	l.user("planner", l.company, "qms.specification.view", "qms.specification.manage", "qms.inspection.view", "qms.admin", "qms.hold.view", "qms.hold.manage", "qms.goods.decide")
	l.user("inspector", l.company, "qms.inspection.view", "qms.inspection.execute", "qms.hold.view", "qms.hold.manage", "qms.ncr.view")
	l.user("stranger", other, "qms.hold.view", "qms.hold.manage", "qms.specification.view", "qms.specification.manage", "qms.inspection.view", "qms.inspection.execute", "qms.admin", "qms.goods.decide")
	l.user("visitor", l.company, "qms.inspection.view", "qms.specification.view")
	if profile == "full" {
		l.planner, l.inspector, l.stranger, l.visitor = l.signIn("planner"), l.signIn("inspector"), l.signIn("stranger"), l.signIn("visitor")
	}
	l.stock = inventory.NewService(inventory.NewRepository(l.pool), nil, nil, inventory.ServiceConfig{}, nil)
	quality := qms.NewService(qms.NewRepository(l.pool))
	quality.SetAuditLogger(shared.NewAuditLogger(l.pool))
	l.stock.SetHoldChecker(quality)
	return l
}

func (l *laboratory) says(c *sweepClient, path string, form url.Values, want string) string {
	l.t.Helper()
	_, said := c.tell(path, form)
	require.Contains(l.t, said, want, path)
	return said
}

func (l *laboratory) shows(c *sweepClient, path string) string {
	l.t.Helper()
	w := c.do(http.MethodGet, path, nil, nil)
	require.Equal(l.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

// thickness is a plan for a product that wants a thickness and a question answered.
func thickness(product, occasion string) url.Values {
	return url.Values{"name": {"Tebal " + occasion}, "product": {product}, "occasion": {occasion}, "sample_kind": {"PERCENT"}, "sample_number": {"10"},
		"criterion": {"Tebal", "Bersih", ""}, "kind": {"MEASURE", "YES_NO", "MEASURE"}, "lower": {"9.5", "", ""}, "upper": {"10.5", "", ""}, "unit": {"mm", "", ""}, "required": {"yes", "no", "yes"}, "instructions": {"Tiga titik", "", ""}}
}

// receives posts a receipt with lines of a product id, a quantity and a lot, and returns it.
func (l *laboratory) receives(lines ...[3]any) int64 {
	l.t.Helper()
	l.n++
	receipt := l.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,'DRAFT',NOW(),'',$4) RETURNING id`, fmt.Sprintf("R%d-%s", l.n, l.suffix), l.supplier, l.warehouse, l.company)
	for _, line := range lines {
		l.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost,lot_number) VALUES($1,$2,$3::numeric,1000,NULLIF($4,''))`, receipt, line[0], line[1], line[2])
	}
	l.says(l.buyer, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, "GRN diposting")
	return receipt
}

// leaves says whether so many can be taken out of the warehouse.
func (l *laboratory) leaves(product int64, lot string, qty float64) bool {
	l.t.Helper()
	l.n++
	_, err := l.stock.PostAdjustment(l.t.Context(), inventory.AdjustmentInput{Code: fmt.Sprintf("OUT-%d-%s", l.n, l.suffix), WarehouseID: l.warehouse, ProductID: product, Qty: -qty, LotNumber: lot, ActorID: 1})
	if err != nil {
		require.ErrorIs(l.t, err, inventory.ErrQualityHold)
	}
	return err == nil
}

func (l *laboratory) inspections(receipt int64) string {
	return l.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',REPLACE(p.name,$3,''),NULLIF(b.lot_number,''),TRIM_SCALE(i.quantity),TRIM_SCALE(i.sample),i.status,h.status,TRIM_SCALE(h.qty)),', ' ORDER BY i.id),'none')
		FROM qms_inspections i JOIN products p ON p.id=i.product_id LEFT JOIN inventory_lots b ON b.id=i.lot_id LEFT JOIN qms_holds h ON h.id=i.hold_id WHERE i.company_id=$1 AND i.reference_module='GRN' AND i.reference_id=$2`, l.company, receipt, l.suffix)
}

// answers posts the results of an inspection that keeps to thickness.
func (l *laboratory) answers(inspection int64, thick, clean string) url.Values {
	form := url.Values{}
	for name, value := range map[string]string{"Tebal": thick, "Bersih": clean} {
		form.Set("value-"+l.text(`SELECT s.id::text FROM qms_inspections i JOIN qms_inspection_plan_steps s ON s.company_id=i.company_id AND s.plan_id=i.plan_id AND s.version=i.plan_version WHERE i.id=$1 AND s.name=$2`, inspection, name), value)
	}
	return form
}

// TestAPlanAsksAboutEveryReceipt: whoever posts a receipt gets an inspection for each product and lot that a plan is about,
// and its goods stay until it has passed.
func TestAPlanAsksAboutEveryReceipt(t *testing.T) {
	l := newLaboratory(t, "full")
	wire, bolt, free := l.product(l.company, "WIRE"), l.product(l.company, "BOLT"), l.product(l.company, "FREE")
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, wire)
	sku := func(product int64) string { return l.text(`SELECT sku FROM products WHERE id=$1`, product) }

	// A form with a mistake comes back as it was, and nobody else writes plans.
	wrong := thickness(sku(wire), "RECEIPT")
	wrong["lower"] = []string{"11", "", ""}
	w := l.planner.do(http.MethodPost, "/qms/plans", wrong, nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	for _, kept := range []string{"Criterion 1: the lower limit is above the upper one", `value="11"`, `value="Tiga titik"`, `value="` + sku(wire) + `"`} {
		require.Contains(t, w.Body.String(), kept)
	}
	wrong = thickness("NO-SUCH", "RECEIPT")
	require.Contains(t, l.planner.do(http.MethodPost, "/qms/plans", wrong, nil).Body.String(), "Product not found")
	require.Equal(t, http.StatusForbidden, l.visitor.do(http.MethodPost, "/qms/plans", thickness(sku(wire), "RECEIPT"), nil).Code)
	require.Equal(t, http.StatusForbidden, l.visitor.do(http.MethodPost, "/qms/plans/rule", url.Values{"rule": {"OFF"}}, nil).Code)
	l.says(l.planner, "/qms/plans", thickness(sku(wire), "RECEIPT"), "The plan was saved")
	plan := l.id(`SELECT id FROM qms_inspection_plans WHERE company_id=$1`, l.company)
	page := fmt.Sprintf("/qms/plans/%d", plan)
	require.Contains(t, l.shows(l.visitor, page), "9.5 – 10.5 mm")
	require.NotContains(t, l.shows(l.visitor, page), page+"/edit")
	require.NotContains(t, l.shows(l.visitor, "/qms/plans"), `action="/qms/plans/rule"`)
	require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodPost, page+"/use", url.Values{"use": {"no"}}, nil).Code)
	require.Contains(t, l.planner.do(http.MethodPost, "/qms/plans", thickness(sku(wire), "RECEIPT"), nil).Body.String(), "There is a plan in use for the same goods")

	// Two lines of a lot are one inspection. The plan of a category is for the products below it.
	above := l.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'Logam',$2) RETURNING id`, "UP"+l.suffix, l.company)
	below := l.id(`INSERT INTO categories(code,name,company_id,parent_id) VALUES($1,'Baut',$2,$3) RETURNING id`, "DOWN"+l.suffix, l.company, above)
	l.exec(`UPDATE products SET category_id=$1 WHERE id IN ($2,$3)`, below, bolt, wire)
	metal := thickness("", "RECEIPT")
	metal.Set("name", "Logam")
	metal.Set("category_id", fmt.Sprint(above))
	metal.Set("sample_kind", "COUNT")
	metal.Set("sample_number", "3")
	l.says(l.planner, "/qms/plans", metal, "The plan was saved")
	receipt := l.receives([3]any{wire, "10", "L1"}, [3]any{wire, "15", "L1"}, [3]any{wire, "4", "L2"}, [3]any{bolt, "2", ""}, [3]any{free, "9", ""})
	require.Equal(t, "WIRE L1 25 3 PLANNED ACTIVE 25, WIRE L2 4 1 PLANNED ACTIVE 4, BOLT 2 2 PLANNED ACTIVE 2", l.inspections(receipt))
	require.True(t, l.leaves(free, "", 9))
	require.False(t, l.leaves(wire, "L1", 1))
	require.False(t, l.leaves(wire, "", 1))
	require.False(t, l.leaves(bolt, "", 1))
	require.Contains(t, l.shows(l.buyer, fmt.Sprintf("/procurement/grns/%d", receipt)), "Not inspected yet")

	// The next version is for what comes later.
	first := l.id(`SELECT MIN(id) FROM qms_inspections WHERE company_id=$1`, l.company)
	at := func(inspection int64) string { return fmt.Sprintf("/qms/inspections/%d", inspection) }
	next := thickness(sku(wire), "RECEIPT")
	next["upper"] = []string{"12", "", ""}
	next.Set("seen", l.text(`SELECT md5(t::text) FROM qms_inspection_plans t WHERE id=$1`, plan))
	l.says(l.planner, page+"/edit", next, "The plan was saved")
	require.Contains(t, l.planner.do(http.MethodPost, page+"/edit", next, nil).Body.String(), "has been changed since you opened the page")
	require.Equal(t, "2", l.text(`SELECT version::text FROM qms_inspection_plans WHERE id=$1`, plan), "the form was made from the first one")
	require.Contains(t, l.shows(l.visitor, page), "9.5 – 12 mm")
	require.Contains(t, l.shows(l.inspector, at(first)), "9.5 – 10.5 mm")

	// Whoever inspects writes what they found, and the limits of that version judge.
	require.NotContains(t, l.shows(l.visitor, at(first)), at(first)+"/results")
	require.Equal(t, http.StatusForbidden, l.visitor.do(http.MethodPost, at(first)+"/results", l.answers(first, "10", "yes"), nil).Code)
	require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodPost, at(first)+"/results", l.answers(first, "10", "yes"), nil).Code)
	w = l.inspector.do(http.MethodPost, at(first)+"/results", l.answers(first, "10; x", "yes"), nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "Tebal: write a number")
	require.Contains(t, w.Body.String(), `value="10; x"`)
	require.Contains(t, l.inspector.do(http.MethodPost, at(first)+"/results", l.answers(first, "", "yes"), nil).Body.String(), "Tebal: enter its result")
	l.says(l.inspector, at(first)+"/results", l.answers(first, "10; 10.5", ""), "Inspection passed")
	require.True(t, l.leaves(wire, "L1", 1))
	require.False(t, l.leaves(wire, "L2", 1))
	l.says(l.inspector, at(first+1)+"/results", l.answers(first+1, "10; 10.6", "yes"), "its goods are on hold until somebody else decides what becomes of them")
	require.Equal(t, "WIRE L1 25 3 PASSED RELEASED 25, WIRE L2 4 1 HOLD ACTIVE 4, BOLT 2 2 PLANNED ACTIVE 2", l.inspections(receipt))
	require.False(t, l.leaves(wire, "L2", 1))
	require.Zero(t, l.id(`SELECT COUNT(*) FROM ncrs WHERE company_id=$1`, l.company), "a report on it is for people to make")
	require.Contains(t, l.inspector.do(http.MethodPost, at(first+1)+"/results", l.answers(first+1, "10", "yes"), nil).Body.String(), "Results can only be recorded on a planned")

	// Goods that wait for their inspection stay. About those that failed somebody else than whoever inspected them decides, on the page of the inspection.
	release := func(inspection int64) string {
		return fmt.Sprintf("/qms/holds/%d/release", l.id(`SELECT hold_id FROM qms_inspections WHERE id=$1`, inspection))
	}
	holds := l.shows(l.planner, "/qms/holds")
	require.NotContains(t, holds, release(first+2))
	require.NotContains(t, holds, release(first+1))
	for _, shown := range []string{at(first + 2), at(first + 1), "whoever has the right qms.goods.decide"} {
		require.Contains(t, holds, shown)
	}
	l.says(l.planner, release(first+2), nil, "wait for their inspection")
	for _, c := range []*sweepClient{l.inspector, l.planner} {
		l.says(c, release(first+1), nil, "These goods failed their inspection: decide on the page of the inspection")
	}
	require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodPost, release(first+1), nil, nil).Code)
	require.False(t, l.leaves(wire, "L2", 1))
	require.Contains(t, l.shows(l.inspector, at(first+1)), "Somebody else than whoever inspected them decides what becomes of them")
	l.atOnce("planner", at(first+1)+"/decide", l.decision(first+1, "", "USE_AS_IS", "4"))
	require.True(t, l.leaves(wire, "L2", 4))
	require.Equal(t, "WIRE L1 25 3 PASSED RELEASED 25, WIRE L2 4 1 CLOSED RELEASED 0, BOLT 2 2 PLANNED ACTIVE 2", l.inspections(receipt))
	require.EqualValues(t, 1, l.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='qms_hold' AND action='release' AND entity_id=(SELECT hold_id::text FROM qms_inspections WHERE id=$1)`, first+1))

	// Out of use, the category counts for the wire as well. A company can want less.
	l.says(l.planner, page+"/use", url.Values{"use": {"no"}}, "Saved")
	require.Equal(t, "WIRE L3 9 3 PLANNED ACTIVE 9", l.inspections(l.receives([3]any{wire, "9", "L3"})))
	l.says(l.planner, page+"/use", url.Values{"use": {"yes"}}, "Saved")
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	receipt = l.receives([3]any{wire, "10", "L4"})
	require.Equal(t, "WIRE L4 10 1 PLANNED", l.inspections(receipt))
	require.True(t, l.leaves(wire, "L4", 1))
	require.Contains(t, l.shows(l.buyer, fmt.Sprintf("/procurement/grns/%d", receipt)), "Has not passed yet, but is not on hold")
	last := l.id(`SELECT MAX(id) FROM qms_inspections WHERE company_id=$1`, l.company)
	l.says(l.inspector, at(last)+"/results", l.answers(last, "1", "no"), "its goods are on hold")
	require.False(t, l.leaves(wire, "L4", 1))
	l.says(l.planner, "/qms/plans/rule", url.Values{"rule": {"OFF"}}, "Saved")
	require.Equal(t, "none", l.inspections(l.receives([3]any{wire, "10", "L5"})))
	require.Equal(t, "HOLD WARN OFF", l.text(`SELECT MIN(meta->>'from')||' '||STRING_AGG(meta->>'to',' ' ORDER BY id) FROM audit_logs WHERE entity='qms_inspection_plan' AND action='rule' AND entity_id=$1::text`, fmt.Sprint(l.company)))
}

// TestOtherReleasesAskForNoInspections: they have no page to make one on.
func TestOtherReleasesAskForNoInspections(t *testing.T) {
	l := newLaboratory(t, "v0.11-finance")
	wire := l.product(l.company, "WIRE")
	plan := l.id(`INSERT INTO qms_inspection_plans(company_id,name,created_by) VALUES($1,'x',1) RETURNING id`, l.company)
	l.exec(`INSERT INTO qms_inspection_plan_versions(company_id,plan_id,version,sample_kind,written_by) VALUES($1,$2,1,'ALL',1)`, l.company, plan)
	l.exec(`UPDATE qms_inspection_plans SET version=1,product_id=$2,occasion='RECEIPT' WHERE id=$1`, plan, wire)
	require.Equal(t, "none", l.inspections(l.receives([3]any{wire, "9", ""})))
}

// TestPartOfALotIsInspected: people plan inspections of goods in stock by product, warehouse, lot and quantity. So many
// stay, and the rest goes on leaving.
func TestPartOfALotIsInspected(t *testing.T) {
	l := newLaboratory(t, "full")
	wire, bolt := l.product(l.company, "WIRE"), l.product(l.company, "BOLT")
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, wire)
	sku := func(product int64) string { return l.text(`SELECT sku FROM products WHERE id=$1`, product) }
	l.receives([3]any{wire, "100", "L1"}, [3]any{wire, "20", "L2"}, [3]any{bolt, "50", ""})
	l.says(l.planner, "/qms/plans", thickness(sku(wire), "STOCK"), "The plan was saved")
	form := func(product, lot, quantity string) url.Values {
		return url.Values{"reference_module": {"INVENTORY"}, "product": {product}, "warehouse_id": {fmt.Sprint(l.warehouse)}, "lot": {lot}, "quantity": {quantity}, "name": {""}}
	}
	for want, wrong := range map[string]url.Values{
		"has only 100 that no other inspection is about": form(sku(wire), "L1", "100.5"),
		"This lot is not in that warehouse":              form(sku(wire), "L9", "1"),
		"has only 0 that no other":                       form(sku(wire), "", "1"),
		"Enter a quantity above zero":                    form(sku(wire), "L1", "0"),
		"Give this inspection a name":                    form(sku(bolt), "", "5"),
		"Enter the product, the warehouse":               form("", "", "5"),
		"are for goods in stock only":                    {"reference_module": {"GRN"}, "name": {"x"}, "product": {sku(wire)}},
	} {
		w := l.inspector.do(http.MethodPost, "/qms/inspections", wrong, nil)
		require.Equal(t, http.StatusBadRequest, w.Code, want)
		require.Contains(t, w.Body.String(), want)
	}
	require.Contains(t, l.inspector.do(http.MethodPost, "/qms/inspections", form(sku(wire), "L9", "7"), nil).Body.String(), `value="7"`)
	require.Equal(t, http.StatusBadRequest, l.stranger.do(http.MethodPost, "/qms/inspections", form(sku(wire), "L1", "1"), nil).Code)
	require.Equal(t, http.StatusForbidden, l.visitor.do(http.MethodPost, "/qms/inspections", form(sku(wire), "L1", "1"), nil).Code)

	// Two people who want the last seventy at once: one gets them.
	require.True(t, l.leaves(wire, "L1", 30))
	l.atOnce("inspector", "/qms/inspections", form(sku(wire), "L1", "40"))
	state := func() string {
		return l.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',TRIM_SCALE(i.quantity),TRIM_SCALE(i.sample),i.status,h.status),', ' ORDER BY i.id),'none') FROM qms_inspections i LEFT JOIN qms_holds h ON h.id=i.hold_id WHERE i.company_id=$1`, l.company)
	}
	require.Equal(t, "40 4 PLANNED ACTIVE", state())
	require.False(t, l.leaves(wire, "L1", 31))
	require.True(t, l.leaves(wire, "L1", 10))
	require.True(t, l.leaves(wire, "", 5), "nobody names a lot: from what is free")
	require.Equal(t, "L1 60 L2 15", l.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),' ' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1`, wire))
	require.True(t, l.leaves(wire, "", 35))
	require.Equal(t, "L1 40 L2 0", l.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),' ' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1`, wire))
	require.False(t, l.leaves(wire, "", 1))

	// They stay where they are, also if the same lot is on hold elsewhere, in part or as a whole.
	shop := l.httpSuite.warehouse(l.company, "SHOP")
	moves := func(qty float64) error {
		l.n++
		_, _, err := l.stock.PostTransfer(t.Context(), inventory.TransferInput{Code: fmt.Sprintf("MV-%d-%s", l.n, l.suffix), ProductID: wire, Qty: qty, SrcWarehouse: l.warehouse, DstWarehouse: shop, LotNumber: "L1", ActorID: 1})
		return err
	}
	here := l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='L1' AND warehouse_id=$2`, wire, l.warehouse)
	there := l.id(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number,qty_on_hand,unit_cost) VALUES($1,$2,'L1',5,1000) RETURNING id`, wire, shop)
	l.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,5,1000)`, shop, wire)
	part := l.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,warehouse_id,lot_id,qty) VALUES($1,'PRODUCT',$2,'x',1,$2,$3,$4,2) RETURNING id`, l.company, wire, shop, there)
	require.ErrorIs(t, moves(1), inventory.ErrQualityHold)
	l.exec(`UPDATE qms_holds SET qty=NULL WHERE id=$1`, part)
	require.ErrorIs(t, moves(1), inventory.ErrQualityHold)
	// A hold that somebody places on the whole lot here is another matter: with that alone it may go where all of it is
	// on hold, and not where a part is.
	l.exec(`UPDATE qms_inspections SET status='CLOSED' WHERE company_id=$1`, l.company)
	l.exec(`UPDATE qms_holds SET status='RELEASED' WHERE company_id=$1 AND id<>$2`, l.company, part)
	l.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,warehouse_id,lot_id) VALUES($1,'PRODUCT',$2,'x',1,$2,$3,$4)`, l.company, wire, l.warehouse, here)
	require.NoError(t, moves(1))
	l.exec(`UPDATE qms_holds SET qty=1 WHERE id=$1`, part)
	require.ErrorIs(t, moves(1), inventory.ErrQualityHold)

	// Goods without a lot, and without a plan: whoever inspects says what they looked at, and only a failure holds.
	loose := form(sku(bolt), "", "20")
	loose.Set("name", "Cek baut / Check bolts")
	l.says(l.inspector, "/qms/inspections", loose, "Inspection planned")
	last := l.id(`SELECT MAX(id) FROM qms_inspections WHERE company_id=$1`, l.company)
	require.True(t, l.leaves(bolt, "", 10))
	l.says(l.inspector, fmt.Sprintf("/qms/inspections/%d/results", last), url.Values{"characteristic_name[]": {"Karat"}, "expected_value[]": {"tidak"}, "actual_value[]": {"ya"}, "is_conforming[]": {"false"}, "notes[]": {""}}, "its goods are on hold")
	require.False(t, l.leaves(bolt, "", 21))
	require.True(t, l.leaves(bolt, "", 20))
	require.False(t, l.leaves(bolt, "", 1))
	// A stock take records what is there, whatever is on hold.
	require.Contains(t, l.shows(l.inspector, "/qms/inspections?status=HOLD"), "Cek baut / Check bolts")
}

// TestAStepWaitsForItsInspection: after a step that a plan is about, the order stays where it is until its pieces have
// passed, and finished goods stay in their warehouse.
func TestAStepWaitsForItsInspection(t *testing.T) {
	f := newBooks(t, "")
	f.user("quality", f.company, "qms.specification.manage", "qms.specification.view", "qms.inspection.view", "qms.inspection.execute")
	f.user("releaser", f.company, "mrp.manage", "qms.hold.view", "qms.hold.manage", "qms.inspection.view", "qms.goods.decide")
	c := f.signIn("quality")
	sku := f.text(`SELECT sku FROM products WHERE id=$1`, f.table)
	first := f.text(`SELECT MIN(o.sequence)::text FROM mrp_routing_operations o JOIN mrp_routings r ON r.id=o.routing_id WHERE r.company_id=$1`, f.company)
	plan := thickness(sku, "PRODUCTION")
	plan.Set("step", "777")
	require.Contains(t, c.do(http.MethodPost, "/qms/plans", plan, nil).Body.String(), "The steps of this product: "+first+" (Rakit)")
	plan.Set("step", first)
	f.tells(c, "/qms/plans", plan, "The plan was saved")
	plan.Set("step", "")
	plan.Set("name", "Barang jadi")
	f.tells(c, "/qms/plans", plan, "The plan was saved")

	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P1", 90, 10, 10)
	order, path := f.order("4")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
	complete := func(quantity, want string) {
		t.Helper()
		f.tells(f.operator, path+"/complete", url.Values{"idempotency_key": {key()}, "quantity": {quantity}, "lot_number": {"T1"}}, want)
	}
	complete("1", "Step "+first+" · Rakit has to be reported as finished and inspected first")
	f.reports(order, "Rakit", "5", "3", "0", false)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM qms_inspections WHERE company_id=$1`, f.company))
	f.reports(order, "Rakit", "5", "1", "0", true)
	state := func() string {
		return f.text(`SELECT STRING_AGG(CONCAT_WS(' ',COALESCE(o.name,'stock'),TRIM_SCALE(i.quantity),TRIM_SCALE(i.sample),i.status,h.status,h.reference_module),', ' ORDER BY i.id) FROM qms_inspections i LEFT JOIN mrp_work_order_operations o ON o.id=i.operation_id LEFT JOIN qms_holds h ON h.id=i.hold_id WHERE i.company_id=$1`, f.company)
	}
	require.Equal(t, "Rakit 4 1 PLANNED ACTIVE WORK_ORDER", state())
	f.tells(f.operator, f.step(order, "Cat"), url.Values{"run_minutes": {"5"}, "good_quantity": {"4"}}, "Waits for its inspection")
	complete("4", "Waits for its inspection")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Not inspected yet")
	hold := f.id(`SELECT id FROM qms_holds WHERE company_id=$1`, f.company)
	f.tells(f.signIn("releaser"), fmt.Sprintf("/mrp/quality-holds/%d/release", hold), nil, "wait for their inspection")

	l := &laboratory{purchasing: &purchasing{httpSuite: f.httpSuite, company: f.company}}
	last := func() (int64, string) {
		id := f.id(`SELECT MAX(id) FROM qms_inspections WHERE company_id=$1`, f.company)
		return id, fmt.Sprintf("/qms/inspections/%d/results", id)
	}
	id, results := last()
	// It fails, and the order goes on when somebody else says so. What was let go is not asked about again.
	f.tells(c, results, l.answers(id, "11", ""), "Inspection failed")
	f.tells(f.operator, f.step(order, "Cat"), url.Values{"run_minutes": {"5"}, "good_quantity": {"4"}}, "The inspection failed: Tebal")
	for _, path := range []string{"/qms/holds/%d/release", "/mrp/quality-holds/%d/release"} {
		f.tells(f.signIn("releaser"), fmt.Sprintf(path, hold), nil, "These goods failed their inspection")
	}
	f.tells(f.signIn("releaser"), fmt.Sprintf("/qms/inspections/%d/decide", id), l.decision(id, "", "USE_AS_IS", "4"), "The decision was carried out")
	f.reports(order, "Cat", "5", "4", "0", true)
	complete("1", "")
	complete("3", "")
	require.Equal(t, "Rakit 4 1 CLOSED RELEASED WORK_ORDER, stock 1 1 PLANNED ACTIVE INSPECTION, stock 3 1 PLANNED ACTIVE INSPECTION", state())
	stock := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	stock.SetHoldChecker(qms.NewService(qms.NewRepository(f.pool)))
	leaves := func(qty float64) error {
		_, err := stock.PostAdjustment(t.Context(), inventory.AdjustmentInput{Code: key() + f.suffix, WarehouseID: f.store, ProductID: f.table, Qty: -qty, LotNumber: "T1", ActorID: f.boss})
		return err
	}
	require.ErrorIs(t, leaves(1), inventory.ErrQualityHold)
	id, results = last()
	f.tells(c, results, l.answers(id, "10", ""), "Inspection passed")
	require.ErrorIs(t, leaves(4), inventory.ErrQualityHold)
	require.NoError(t, leaves(3))
	require.ErrorIs(t, leaves(1), inventory.ErrQualityHold)
}
