//go:build integration

package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
)

// decision is the form for goods of an inspection, of a lot or a warehouse if there are several parts, as its page shows it.
func (l *laboratory) decision(inspection int64, where, what, quantity string) url.Values {
	l.t.Helper()
	form := url.Values{"decision": {what}, "quantity": {quantity}, "reason": {"Sudah dilihat / seen"}}
	if l.text(`SELECT (operation_id IS NOT NULL)::text FROM qms_inspections WHERE id=$1`, inspection) == "true" {
		form.Set("goods", "0")
		form.Set("waiting", l.text(`SELECT TRIM_SCALE(LEAST(i.quantity-COALESCE((SELECT SUM(d.quantity) FROM qms_goods_decisions d WHERE d.inspection_id=i.id),0),s.good_quantity-o.completed_qty))::text FROM qms_inspections i JOIN mrp_work_order_operations s ON s.id=i.operation_id JOIN mrp_work_orders o ON o.id=s.work_order_id WHERE i.id=$1`, inspection))
		return form
	}
	part := l.id(`SELECT h.id FROM qms_inspections i JOIN qms_holds h ON i.hold_id IN (h.id,h.part_of) JOIN warehouses w ON w.id=h.warehouse_id LEFT JOIN inventory_lots b ON b.id=h.lot_id WHERE i.id=$1 AND ($2='' OR $2 IN (w.name,b.lot_number)) ORDER BY h.id LIMIT 1`, inspection, where)
	form.Set("goods", fmt.Sprint(part))
	form.Set("waiting", l.text(`SELECT TRIM_SCALE(qty)::text FROM qms_holds WHERE id=$1`, part))
	form.Set("warehouse_id", l.text(`SELECT warehouse_id::text FROM qms_holds WHERE id=$1`, part))
	form.Set("lot", l.text(`SELECT COALESCE((SELECT b.lot_number FROM inventory_lots b WHERE b.id=h.lot_id),'') FROM qms_holds h WHERE h.id=$1`, part))
	return form
}

// offered are the forms for goods on the page of an inspection, by the lot, "loose" for goods without one, or "step".
func (l *laboratory) offered(c *sweepClient, inspection int64) map[string]url.Values {
	forms := map[string]url.Values{}
	for _, part := range strings.Split(l.shows(c, fmt.Sprintf("/qms/inspections/%d", inspection)), "/decide\"")[1:] {
		part, _, _ = strings.Cut(part, "</form>")
		form := url.Values{"reason": {"x"}}
		for _, name := range []string{"goods", "warehouse_id", "lot", "waiting"} {
			form.Set(name, regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(part)[1])
		}
		for _, choice := range regexp.MustCompile(`<option value="([A-Z_]+)"`).FindAllStringSubmatch(part, -1) {
			form.Add("offers", choice[1])
		}
		where := cmp.Or(form.Get("lot"), "loose")
		if form.Get("goods") == "0" {
			where = "step"
		}
		forms[where] = form
	}
	return forms
}

// ownAccounts are accounts of the company for what leaves the stock.
func (l *laboratory) ownAccounts() (stock, loss, received int64) {
	l.t.Cleanup(func() { l.exec(`DELETE FROM account_mappings WHERE company_id=$1`, l.company) })
	own := func(module, key, kind string) int64 {
		l.n++
		account := l.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3,$4) RETURNING id`, fmt.Sprint("Q", l.n, "-", l.suffix[8:]), key, kind, l.company)
		l.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, module, key, account, l.company)
		return account
	}
	return own("INVENTORY", "inventory.adjustment.inventory", "ASSET"), own("INVENTORY", "inventory.adjustment.loss", "EXPENSE"), own("GRN", "grn.grir", "LIABILITY")
}

// fails receives goods of a new product that a plan is about, and says that they are bad.
func (l *laboratory) fails(name, quantity, lot string) (product, receipt, inspection int64) {
	l.t.Helper()
	product = l.product(l.company, name)
	l.exec(`UPDATE products SET track_batch=$2<>'' WHERE id=$1`, product, lot)
	l.says(l.planner, "/qms/plans", thickness(l.text(`SELECT sku FROM products WHERE id=$1`, product), "RECEIPT"), "The plan was saved")
	receipt = l.receives([3]any{product, quantity, lot})
	inspection = l.last()
	l.judges(inspection, "11", "Inspection failed")
	return product, receipt, inspection
}

// TestSomebodyDecidesAboutFailedGoods: each decision moves the goods that it is about, with their lot and their journal, and
// takes only those off their hold.
func TestSomebodyDecidesAboutFailedGoods(t *testing.T) {
	l := newLaboratory(t, "full")
	stock, loss, received := l.ownAccounts()
	_, alone := l.everything("alone", l.company)
	_, colleague := l.everything("colleague", l.company)
	l.user("blind", l.company, "qms.inspection.view", "qms.inspection.execute", "qms.hold.view", "qms.hold.manage", "qms.admin")
	l.inspector = alone
	wire, receipt, inspection := l.fails("WIRE", "30", "L1")
	at := fmt.Sprintf("/qms/inspections/%d", inspection)
	state := func() string {
		return l.text(`SELECT CONCAT_WS(' ',i.status,h.status,TRIM_SCALE(h.qty),'of',(SELECT TRIM_SCALE(b.qty) FROM inventory_balances b WHERE b.product_id=$2 AND b.warehouse_id=$3),(SELECT TRIM_SCALE(b.qty_on_hand) FROM inventory_lots b WHERE b.product_id=$2 AND b.warehouse_id=$3))
			FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, inspection, wire, l.warehouse)
	}
	decides := func(c *sweepClient, what, quantity, want string, more ...string) {
		t.Helper()
		form := l.decision(inspection, "", what, quantity)
		for i := 0; i < len(more); i += 2 {
			form.Set(more[i], more[i+1])
		}
		l.says(c, at+"/decide", form, want)
	}
	const did, waits = "The decision was carried out", "HOLD ACTIVE 30 of 30 30"

	// Not whoever inspected them, whatever rights they have, and nobody without the right for it.
	require.NotContains(t, l.shows(alone, at), at+"/decide")
	require.Contains(t, l.shows(alone, at), "You have inspected them, so somebody else decides")
	require.Contains(t, l.shows(colleague, at), at+"/decide")
	require.Contains(t, l.shows(colleague, at), "Goods in a warehouse cannot be made again here")
	blind := l.signIn("blind")
	require.NotContains(t, l.shows(blind, at), at+"/decide")
	require.Contains(t, l.shows(blind, at), "that takes the right qms.goods.decide")
	for _, action := range []string{"/decide", "/not-found"} {
		require.Equal(t, http.StatusForbidden, blind.do(http.MethodPost, at+action, l.decision(inspection, "", "USE_AS_IS", "1"), nil).Code)
		require.Equal(t, http.StatusNotFound, l.stranger.do(http.MethodPost, at+action, l.decision(inspection, "", "USE_AS_IS", "1"), nil).Code)
	}
	decides(alone, "USE_AS_IS", "1", "Whoever inspected these goods, or withdrew the inspection, does not let them go")
	decides(colleague, "REWORK", "1", "Choose one of the decisions")
	decides(colleague, "SCRAP", "31", "Only 30 wait for a decision")
	decides(colleague, "SCRAP", "-1", "")
	decides(colleague, "SCRAP", "0", "Enter a quantity above zero")
	decides(colleague, "SCRAP", "0.00001", "at most four digits")
	decides(colleague, "SCRAP", "1", "Write the reason", "reason", " ")
	decides(colleague, "RETURN", "1", "Choose the receipt that brought these goods", "receipt", "0")
	decides(colleague, "SCRAP", "1", "The goods have changed since they were shown", "goods", "0")
	elsewhere := l.receives([3]any{l.product(l.company, "OTHER"), "5", ""})
	decides(colleague, "RETURN", "1", "Choose the receipt that brought these goods", "receipt", fmt.Sprint(elsewhere))
	l.says(colleague, at+"/not-found", url.Values{"reason": {"x"}}, "There is nothing to decide")
	require.Equal(t, waits, state())
	require.Zero(t, l.id(`SELECT COUNT(*) FROM qms_goods_decisions WHERE company_id=$1`, l.company))

	// Used as they are: so many may go, and nothing is posted.
	goods := l.balance(stock)
	decides(colleague, "USE_AS_IS", "5", did)
	require.Equal(t, "HOLD ACTIVE 25 of 30 30", state())
	require.Equal(t, goods, l.balance(stock))
	require.False(t, l.leaves(wire, "L1", 6))
	require.True(t, l.leaves(wire, "L1", 5))

	// Scrapped, by a form that was sent twice.
	form := l.decision(inspection, "", "SCRAP", "4")
	form.Set("once", "mark")
	l.says(colleague, at+"/decide", form, did)
	again := l.decision(inspection, "", "SCRAP", "4")
	again.Set("once", "mark")
	_, said := colleague.tell(at+"/decide", again)
	require.NotContains(t, said, did)
	l.says(colleague, at+"/decide", form, "")
	require.Equal(t, "HOLD ACTIVE 21 of 21 21", state())
	require.Equal(t, []int64{-4000, 4000}, []int64{l.balance(stock) - goods, l.balance(loss)})
	l.says(colleague, at+"/decide", url.Values{"decision": {"SCRAP"}, "quantity": {"4"}, "reason": {"x"}, "goods": form["goods"], "waiting": form["waiting"]}, "The goods have changed since they were shown")

	// Back to the supplier, who has billed them already: the return has left, and its page makes the debit note.
	line := l.id(`SELECT id FROM grn_lines WHERE grn_id=$1`, receipt)
	invoice := l.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,grn_id,currency,subtotal,total,status,due_at,posted_at) VALUES($1,$2,$3,$4,'IDR',30000,30000,'POSTED',NOW(),NOW()) RETURNING id`, "B"+l.suffix, l.supplier, l.company, receipt)
	l.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,grn_line_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,$3,'x',30,1000,30000,30000)`, invoice, line, wire)
	owed := l.balance(received)
	decides(colleague, "RETURN", "6", did, "receipt", fmt.Sprint(receipt))
	require.Equal(t, "HOLD ACTIVE 15 of 15 15", state())
	back := l.id(`SELECT id FROM goods_return_grns WHERE company_id=$1 AND status='CONFIRMED' AND grn_id=$2`, l.company, receipt)
	require.Equal(t, "6 1", l.text(`SELECT TRIM_SCALE(SUM(x.quantity_returned))||' '||COUNT(d.id) FROM goods_return_grn_lines x JOIN qms_goods_decisions d ON d.goods_return_id=x.goods_return_grn_id WHERE x.goods_return_grn_id=$1`, back))
	require.Equal(t, []int64{-10000, 6000, 4000}, []int64{l.balance(stock) - goods, l.balance(received) - owed, l.balance(loss)})
	require.Contains(t, l.shows(colleague, at), fmt.Sprintf("/procurement/returns/%d", back))
	credit := fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", back)
	require.Contains(t, l.shows(l.buyer, fmt.Sprintf("/procurement/returns/%d", back)), credit)
	l.buyer.do(http.MethodPost, credit, nil, nil)
	require.Equal(t, "6000.00", l.text(`SELECT SUM(total)::numeric(18,2)::text FROM ap_debit_notes WHERE goods_return_grn_id=$1`, back))

	// In a month that is closed nothing happens.
	l.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'HARD_CLOSED' FROM periods WHERE $2::date BETWEEN start_date AND end_date ON CONFLICT DO NOTHING`, l.company, l.text(`SELECT (NOW() AT TIME ZONE 'Asia/Jakarta')::date::text`))
	l.exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE company_id=$1`, l.company)
	for what, more := range map[string]string{"SCRAP": "0", "RETURN": fmt.Sprint(receipt)} {
		decides(colleague, what, "1", "clos", "receipt", more)
	}
	require.Equal(t, "HOLD ACTIVE 15 of 15 15", state())
	require.EqualValues(t, 3, l.id(`SELECT COUNT(*) FROM qms_goods_decisions WHERE company_id=$1`, l.company))
	require.EqualValues(t, 1, l.id(`SELECT COUNT(*) FROM goods_return_grns WHERE company_id=$1`, l.company))
	l.exec(`UPDATE accounting_periods SET status='OPEN' WHERE company_id=$1`, l.company)

	// Two people about the same goods: the second sees that they have changed.
	forms := []url.Values{l.decision(inspection, "", "SCRAP", "8"), l.decision(inspection, "", "USE_AS_IS", "15")}
	clients, answers := []*sweepClient{colleague, l.planner}, make([]string, 2)
	var both sync.WaitGroup
	for i := range forms {
		both.Go(func() { _, answers[i] = clients[i].tell(at+"/decide", forms[i]) })
	}
	both.Wait()
	require.NotEqual(t, strings.Contains(answers[0], did), strings.Contains(answers[1], did))
	if l.text(`SELECT status FROM qms_inspections WHERE id=$1`, inspection) == "HOLD" {
		require.Equal(t, "HOLD ACTIVE 7 of 7 7", state())
		require.False(t, l.leaves(wire, "L1", 1))
		decides(colleague, "USE_AS_IS", "7", did)
	}

	// With the last of them the inspection is closed, and nothing is on hold.
	require.Equal(t, "CLOSED RELEASED 0", l.text(`SELECT CONCAT_WS(' ',i.status,h.status,TRIM_SCALE(h.qty)) FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, inspection))
	require.True(t, l.leaves(wire, "L1", 7))
	decides(colleague, "USE_AS_IS", "1", "There is nothing to decide")
	require.NotContains(t, l.shows(colleague, at), at+"/decide")
	require.Contains(t, l.shows(colleague, at), "Sudah dilihat/seen")
	require.Equal(t, l.text(`SELECT COUNT(*)::text FROM qms_goods_decisions WHERE company_id=$1`, l.company), l.text(`SELECT COUNT(*)::text FROM audit_logs WHERE entity='qms_inspection' AND action='decide' AND entity_id=$1::text AND meta->>'reason'='Sudah dilihat/seen'`, fmt.Sprint(inspection)))
}

// TestADecisionNamesPiecesAndUnits: who knows which pieces leave says so, never more than leave, and may count in a further
// unit of the product.
func TestADecisionNamesPiecesAndUnits(t *testing.T) {
	l := newLaboratory(t, "full")
	l.ownAccounts()
	_, colleague := l.everything("colleague", l.company)
	pump, receipt, inspection := l.fails("PUMP", "24", "")
	l.exec(`UPDATE products SET track_serial=TRUE WHERE id=$1`, pump)
	piece := map[string]string{}
	for _, number := range []string{"S1", "S2", "S3"} {
		piece[number] = fmt.Sprint(l.id(`INSERT INTO inventory_serials(product_id,warehouse_id,serial_number,status) VALUES($1,$2,$3,'IN_STOCK') RETURNING id`, pump, l.warehouse, number+l.suffix))
	}
	box := l.id(`INSERT INTO product_units(product_id,unit_id,num,created_by) SELECT $1,u.id,12,1 FROM units u WHERE u.id<>(SELECT unit_id FROM products WHERE id=$1) ORDER BY u.id LIMIT 1 RETURNING id`, pump)
	at := fmt.Sprintf("/qms/inspections/%d", inspection)
	decides := func(what, quantity, want string, more url.Values) {
		t.Helper()
		form := l.decision(inspection, "", what, quantity)
		for name, values := range more {
			form[name] = values
		}
		l.says(colleague, at+"/decide", form, want)
	}
	page := l.shows(colleague, at)
	for _, shown := range []string{"S1" + l.suffix, fmt.Sprintf(`<option value="%d"`, box), "(12 "} {
		require.Contains(t, page, shown)
	}
	decides("SCRAP", "1", "More serial numbers", url.Values{"serial": {piece["S1"], piece["S2"]}})
	decides("USE_AS_IS", "1", "only named for goods that leave", url.Values{"serial": {piece["S1"]}})
	decides("SCRAP", "1", "", url.Values{"serial": {"999999999"}})
	require.Equal(t, "24", l.text(`SELECT TRIM_SCALE(qty)::text FROM inventory_balances WHERE product_id=$1`, pump))
	decides("SCRAP", "2", "The decision was carried out", url.Values{"serial": {piece["S2"], piece["S2"]}})
	decides("RETURN", "2", "The decision was carried out", url.Values{"serial": {piece["S3"], piece["S1"]}, "receipt": {fmt.Sprint(receipt)}})
	require.Equal(t, "S1 VOID PURCHASE_RETURN, S2 VOID QMS, S3 VOID PURCHASE_RETURN", l.text(`SELECT STRING_AGG(REPLACE(s.serial_number,$2,'')||' '||s.status||' '||x.ref_module,', ' ORDER BY s.serial_number) FROM inventory_serials s LEFT JOIN inventory_tx x ON x.id=s.left_tx_id WHERE s.product_id=$1`, pump, l.suffix))
	decides("SCRAP", "2", "Only 20 wait for a decision", url.Values{"unit": {fmt.Sprint(box)}})
	decides("SCRAP", "1", "does not have that unit", url.Values{"unit": {"999999999"}})
	decides("SCRAP", "1", "The decision was carried out", url.Values{"unit": {fmt.Sprint(box)}})
	require.Equal(t, "8", l.text(`SELECT TRIM_SCALE(qty)::text FROM inventory_balances WHERE product_id=$1`, pump))
	require.Equal(t, "2 2 12", l.text(`SELECT STRING_AGG(TRIM_SCALE(quantity)::text,' ' ORDER BY id) FROM qms_goods_decisions WHERE inspection_id=$1`, inspection))
}

// TestPiecesOfAStepAreMadeAgain: they do not count as good any more, and the step is open, reported and inspected again.
// The order goes on when the last piece is decided.
func TestPiecesOfAStepAreMadeAgain(t *testing.T) {
	f := newBooks(t, "")
	f.user("quality", f.company, "qms.specification.manage", "qms.specification.view", "qms.inspection.view", "qms.inspection.execute", "qms.admin")
	f.user("decider", f.company, "qms.inspection.view", "qms.goods.decide")
	quality, decider := f.signIn("quality"), f.signIn("decider")
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P1", 90, 10, 10)
	order, path := f.order("4")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
	plan := thickness(f.text(`SELECT sku FROM products WHERE id=$1`, f.table), "PRODUCTION")
	plan.Set("step", f.text(`SELECT MIN(o.sequence)::text FROM mrp_routing_operations o JOIN mrp_routings r ON r.id=o.routing_id WHERE r.company_id=$1`, f.company))
	f.tells(quality, "/qms/plans", plan, "The plan was saved")
	l := &laboratory{purchasing: &purchasing{httpSuite: f.httpSuite, company: f.company}, inspector: quality}
	step := func() string {
		return f.text(`SELECT STRING_AGG(CONCAT_WS(' ',name,status,TRIM_SCALE(good_quantity),TRIM_SCALE(scrap_quantity)),', ' ORDER BY sequence) FROM mrp_work_order_operations WHERE work_order_id=$1`, order)
	}
	decides := func(inspection int64, what, quantity, want string) {
		t.Helper()
		l.says(decider, fmt.Sprintf("/qms/inspections/%d/decide", inspection), l.decision(inspection, "", what, quantity), want)
	}
	const did = "The decision was carried out"
	f.reports(order, "Rakit", "5", "4", "0", true)
	first := l.last()
	l.judges(first, "11", "Inspection failed")
	page := f.page(decider, fmt.Sprintf("/qms/inspections/%d", first))
	require.Contains(t, page, "Make again at this step")
	require.NotContains(t, page, `value="RETURN"`)
	decides(first, "RETURN", "1", "Choose one of the decisions")
	decides(first, "SCRAP", "1", did)
	require.Equal(t, "Rakit COMPLETED 3 1, Cat READY 0 0", step())
	f.tells(f.operator, f.step(order, "Cat"), url.Values{"run_minutes": {"5"}, "good_quantity": {"1"}}, "The inspection failed: Tebal")
	decides(first, "REWORK", "2", did)
	require.Equal(t, "Rakit IN_PROGRESS 1 1, Cat PENDING 0 0", step())
	f.tells(f.operator, f.step(order, "Rakit"), url.Values{"run_minutes": {"5"}, "good_quantity": {"2"}, "complete": {"true"}}, "The inspection failed: Tebal")
	decides(first, "SCRAP", "2", "Only 1 wait for a decision")
	decides(first, "USE_AS_IS", "1", did)
	require.Equal(t, "CLOSED RELEASED", f.text(`SELECT i.status||' '||h.status FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, first))

	// The two are reported and inspected again, and those alone. What was decided about stays reported.
	f.reports(order, "Rakit", "5", "2", "0", true)
	second := l.last()
	require.Equal(t, "2 PLANNED", f.text(`SELECT TRIM_SCALE(quantity)||' '||status FROM qms_inspections WHERE id=$1`, second))
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Quality has decided")
	for _, report := range []string{"4", "-2"} {
		id := f.id(`SELECT id FROM mrp_operation_reports WHERE work_order_id=$1 AND good_quantity=$2::numeric ORDER BY id LIMIT 1`, order, report)
		f.tells(f.c, fmt.Sprintf("%s/reports/%d/take-back", path, id), url.Values{"reason": {"salah"}}, "Quality has decided about pieces of this step")
	}
	l.judges(second, "10", "Inspection passed")
	require.Equal(t, "Rakit COMPLETED 3 1, Cat READY 0 0", step())

	// Once the next step has begun, nothing is made again, but it can be scrapped.
	f.tells(quality, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	order, path = f.order("4")
	f.tells(f.c, path+"/start", nil, "")
	f.reports(order, "Rakit", "5", "4", "0", true)
	third := l.last()
	f.reports(order, "Cat", "5", "1", "0", false)
	l.judges(third, "11", "Inspection failed")
	decides(third, "REWORK", "1", "The step after it has been worked on")
	require.Equal(t, "Rakit COMPLETED 4 0, Cat IN_PROGRESS 1 0", step())
	decides(third, "SCRAP", "1", did)
	require.Equal(t, "Rakit COMPLETED 3 1, Cat IN_PROGRESS 1 0", step())
	require.Equal(t, "ACTIVE", f.text(`SELECT h.status FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, third))

	// Finished goods of an order that are counted out of their lot stay on its hold, but nobody decides about them here. As
	// many good pieces as were received stay on the step.
	order, path = f.order("4")
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
	f.reports(order, "Rakit", "5", "4", "0", true)
	fourth := l.last()
	f.reports(order, "Cat", "5", "4", "0", true)
	f.tells(f.operator, path+"/complete", url.Values{"idempotency_key": {key()}, "quantity": {"3"}, "lot_number": {"T4"}}, "Saved")
	l.judges(fourth, "11", "Inspection failed")
	_, keeper := f.everything("keeper", f.company)
	lot := f.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='T4' AND warehouse_id=$2`, f.table, f.store)
	l.says(keeper, fmt.Sprintf("/inventory/lots/%d/count", lot), url.Values{"qty": {"1"}}, "The count of the lot was saved")
	part := `SELECT h.status||' '||TRIM_SCALE(h.qty) FROM qms_holds h WHERE h.part_of=(SELECT hold_id FROM qms_inspections WHERE id=$1)`
	require.Equal(t, "ACTIVE 2", f.text(part, fourth))
	decides(fourth, "SCRAP", "2", "Only 1 wait for a decision")
	decides(fourth, "REWORK", "1", "The step after it has been worked on")
	decides(fourth, "SCRAP", "1", did)
	require.Equal(t, "Rakit COMPLETED 3 1, Cat COMPLETED 4 0", step())
	forms := l.offered(decider, fourth)
	require.Len(t, forms, 2)
	for where, quantity := range map[string]string{"T4": "1", "loose": "2"} {
		form := forms[where]
		require.Equal(t, quantity, form.Get("waiting"), where)
		form.Set("decision", "USE_AS_IS")
		form.Set("quantity", quantity)
		l.says(decider, fmt.Sprintf("/qms/inspections/%d/decide", fourth), form, did)
	}
	require.Equal(t, "RELEASED 0", f.text(part, fourth))
}

// TestFinishedGoodsOfAStepThatFailed: when the order is done, its bad goods are scrapped out of their lot, and those that
// were sold before wait for nobody. Only what works is offered.
func TestFinishedGoodsOfAStepThatFailed(t *testing.T) {
	f := newBooks(t, "")
	f.user("quality", f.company, "qms.specification.manage", "qms.specification.view", "qms.inspection.view", "qms.inspection.execute", "qms.admin")
	quality := f.signIn("quality")
	_, keeper := f.everything("keeper", f.company)
	l := &laboratory{purchasing: &purchasing{httpSuite: f.httpSuite, company: f.company, warehouse: f.store}, inspector: quality}
	l.stock = inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil)
	l.stock.SetHoldChecker(qms.NewService(qms.NewRepository(f.pool)))
	f.receives(f.leg, "", 0, 100, 10)
	f.receives(f.paint, "P1", 90, 10, 10)
	plan := thickness(f.text(`SELECT sku FROM products WHERE id=$1`, f.table), "PRODUCTION")
	plan.Set("step", f.text(`SELECT MIN(o.sequence)::text FROM mrp_routing_operations o JOIN mrp_routings r ON r.id=o.routing_id WHERE r.company_id=$1`, f.company))
	f.tells(quality, "/qms/plans", plan, "The plan was saved")
	f.tells(quality, "/qms/plans/rule", url.Values{"rule": {"WARN"}}, "Saved")
	made := func(lot, sold string) (inspection int64) {
		t.Helper()
		order, path := f.order("4")
		f.tells(f.operator, path+"/materials/issue", f.issues(path, "8", "0.4", "P1"), "The material was issued")
		f.reports(order, "Rakit", "5", "4", "0", true)
		inspection = l.last()
		f.reports(order, "Cat", "5", "4", "0", true)
		f.tells(f.operator, path+"/complete", url.Values{"idempotency_key": {key()}, "quantity": {"4"}, "lot_number": {lot}}, "Saved")
		require.Equal(t, "COMPLETED", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order))
		if sold != "" {
			quantity, err := strconv.ParseFloat(sold, 64)
			require.NoError(t, err)
			require.True(t, l.leaves(f.table, lot, quantity))
		}
		l.judges(inspection, "11", "Inspection failed")
		return inspection
	}
	at := func(inspection int64) string { return fmt.Sprintf("/qms/inspections/%d", inspection) }
	decides := func(inspection int64, where, what, quantity, want string) {
		t.Helper()
		form, found := l.offered(keeper, inspection)[where]
		require.True(t, found, where)
		form.Set("decision", what)
		form.Set("quantity", quantity)
		l.says(keeper, at(inspection)+"/decide", form, want)
	}
	const did = "The decision was carried out"
	stock := func() string {
		return f.text(`SELECT TRIM_SCALE(b.qty)||' '||(SELECT STRING_AGG(x.lot_number||' '||TRIM_SCALE(x.qty_on_hand),', ' ORDER BY x.lot_number) FROM inventory_lots x WHERE x.product_id=b.product_id AND x.qty_on_hand>0) FROM inventory_balances b WHERE b.product_id=$1 AND b.warehouse_id=$2`, f.table, f.store)
	}
	first := made("T4", "")
	forms := l.offered(keeper, first)
	require.Len(t, forms, 1)
	require.Equal(t, []string{"USE_AS_IS", "SCRAP"}, forms["T4"]["offers"])
	decides(first, "T4", "REWORK", "1", "Choose one of the decisions")
	decides(first, "T4", "SCRAP", "5", "Only 4 wait for a decision")

	// Another hold on the same goods is named.
	f.tells(keeper, "/qms/holds", url.Values{"product": {f.text(`SELECT sku FROM products WHERE id=$1`, f.table)}, "lot": {"T4"}, "warehouse_id": {fmt.Sprint(f.store)}, "reason": {"Penarikan"}}, "The goods are on hold")
	other := f.id(`SELECT MAX(id) FROM qms_holds WHERE company_id=$1`, f.company)
	decides(first, "T4", "SCRAP", "3", fmt.Sprintf("These goods are on hold by #%d as well (Penarikan); release that one first", other))
	require.Equal(t, "4 T4 4", stock())
	f.tells(keeper, fmt.Sprintf("/qms/holds/%d/release", other), nil, "released")

	goods, loss := f.balance(f.goods)+f.balance(f.stock), f.balance(f.loss)
	decides(first, "T4", "SCRAP", "3", did)
	require.Equal(t, "1 T4 1", stock())
	lost := f.balance(f.loss) - loss
	require.Positive(t, lost)
	require.Equal(t, lost, goods-f.balance(f.goods)-f.balance(f.stock))
	require.False(t, l.leaves(f.table, "T4", 1))
	require.Equal(t, "1", l.offered(keeper, first)["T4"].Get("waiting"))
	decides(first, "T4", "USE_AS_IS", "1", did)
	require.Equal(t, "CLOSED RELEASED", f.text(`SELECT i.status||' '||h.status FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, first))
	require.True(t, l.leaves(f.table, "T4", 1))

	// Goods without a lot, of which one was sold: those of another order are not kept for what was scrapped.
	second := made("T5", "1")
	lot := f.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='T5'`, f.table)
	f.exec(`UPDATE inventory_tx_lines SET lot_id=NULL WHERE lot_id=$1`, lot) // as goods from before there were lots
	f.exec(`UPDATE inventory_lots SET qty_on_hand=0 WHERE id=$1`, lot)
	decides(second, "loose", "SCRAP", "2", did)
	f.exec(`UPDATE inventory_balances SET qty=qty+5 WHERE product_id=$1 AND warehouse_id=$2`, f.table, f.store)
	require.False(t, l.leaves(f.table, "", 5), "one was sold, so that two may be on hold")
	require.True(t, l.leaves(f.table, "", 4))
	f.exec(`UPDATE inventory_balances SET qty=1 WHERE product_id=$1 AND warehouse_id=$2`, f.table, f.store)
	decides(second, "loose", "USE_AS_IS", "1", did)
	require.Empty(t, l.offered(keeper, second))
	require.Equal(t, "HOLD", f.text(`SELECT status FROM qms_inspections WHERE id=$1`, second))
	require.Contains(t, l.shows(keeper, at(second)), "They are neither at the step nor in a warehouse any more")
	f.tells(keeper, at(second)+"/not-found", url.Values{"reason": {"Terjual"}}, "Nobody waits for those goods any more")
	require.Equal(t, "CLOSED RELEASED", f.text(`SELECT i.status||' '||h.status FROM qms_inspections i JOIN qms_holds h ON h.id=i.hold_id WHERE i.id=$1`, second))
	require.True(t, l.leaves(f.table, "", 1))
}

// TestDecisionsLockAsEverybodyDoes: by warehouse, whichever part of the hold is older.
func TestDecisionsLockAsEverybodyDoes(t *testing.T) {
	l := newLaboratory(t, "full")
	_, colleague := l.everything("colleague", l.company)
	home, shop := l.warehouse, l.httpSuite.warehouse(l.company, "SHOP")
	require.Greater(t, shop, home)
	l.warehouse = shop
	product, _, inspection := l.fails("TWO", "14", "")
	l.counts(product, 4)
	l.warehouse = home
	l.counts(product, -4) // found there
	form := l.decision(inspection, "", "USE_AS_IS", "10")
	require.Equal(t, fmt.Sprint(shop), form.Get("warehouse_id"))

	tx, err := l.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	lock := `SELECT 1 FROM inventory_balances WHERE product_id=$1 AND warehouse_id=$2 FOR UPDATE`
	_, err = tx.Exec(t.Context(), lock, product, home)
	require.NoError(t, err)
	var said string
	var all sync.WaitGroup
	all.Go(func() { _, said = colleague.tell(fmt.Sprintf("/qms/inspections/%d/decide", inspection), form) })
	l.waitForLock()
	_, err = tx.Exec(t.Context(), lock, product, shop)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	all.Wait()
	require.Contains(t, said, "The decision was carried out")
}

// TestGoodsThatLostTheirLotGoBackIntoItFirst: a receipt brought a lot, so without it nothing can go back.
func TestGoodsThatLostTheirLotGoBackIntoItFirst(t *testing.T) {
	l := newLaboratory(t, "full")
	l.ownAccounts()
	_, colleague := l.everything("colleague", l.company)
	product, receipt, inspection := l.fails("LOST", "10", "L7")
	lot := l.id(`SELECT id FROM inventory_lots WHERE product_id=$1`, product)
	count := func(qty string) {
		t.Helper()
		l.says(colleague, fmt.Sprintf("/inventory/lots/%d/count", lot), url.Values{"qty": {qty}}, "The count of the lot was saved")
	}
	at, says := fmt.Sprintf("/qms/inspections/%d", inspection), "To send them back, count them into it first on the page of lots:"
	require.NotContains(t, l.shows(colleague, at), says)
	count("0")
	require.NotContains(t, l.offered(colleague, inspection)["loose"]["offers"], "RETURN")
	require.Contains(t, l.shows(colleague, at), says)
	require.Contains(t, l.shows(colleague, at), "<strong data-verbatim>L7</strong>")
	count("10")
	form := l.offered(colleague, inspection)["L7"]
	require.Contains(t, form["offers"], "RETURN")
	form.Set("decision", "RETURN")
	form.Set("quantity", "10")
	form.Set("receipt", fmt.Sprint(receipt))
	l.says(colleague, at+"/decide", form, "The decision was carried out")
}

// TestAHoldFollowsGoodsIntoAnotherLot: one on a whole lot or on a receipt keeps as many in the lot that they were counted into,
// and all of it goes with any part.
func TestAHoldFollowsGoodsIntoAnotherLot(t *testing.T) {
	l := newLaboratory(t, "full")
	_, keeper := l.everything("keeper", l.company)
	wire, loose := l.product(l.company, "WIRE"), l.product(l.company, "LOOSE")
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, wire)
	l.receives([3]any{wire, "10", "A"}, [3]any{wire, "6", "C"}, [3]any{wire, "1", "B"})
	number := func(receipt int64) string { return l.text(`SELECT number FROM grns WHERE id=$1`, receipt) }
	counts := func(product int64, lot, qty string) {
		t.Helper()
		id := l.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number=$2 AND warehouse_id=$3`, product, lot, l.warehouse)
		l.says(keeper, fmt.Sprintf("/inventory/lots/%d/count", id), url.Values{"qty": {qty}}, "The count of the lot was saved")
	}
	held := func(product int64) string {
		return l.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',COALESCE(b.lot_number,'loose'),TRIM_SCALE(h.qty)),', ' ORDER BY b.lot_number NULLS LAST),'none') FROM qms_holds h LEFT JOIN inventory_lots b ON b.id=h.lot_id WHERE h.product_id=$1 AND h.part_of IS NOT NULL AND h.qty>0 AND h.status='ACTIVE' AND h.company_id=$2`, product, l.company)
	}
	sku := func(product int64) string { return l.text(`SELECT sku FROM products WHERE id=$1`, product) }
	for _, lot := range []string{"A", "C"} {
		l.says(keeper, "/qms/holds", url.Values{"product": {sku(wire)}, "lot": {lot}, "warehouse_id": {fmt.Sprint(l.warehouse)}, "reason": {"Retak"}}, "The goods are on hold")
	}

	// Out of two lots on hold: those without a lot are both, and then those that go into B.
	counts(wire, "A", "7")
	require.Equal(t, "loose 3", held(wire))
	counts(wire, "C", "4")
	require.Equal(t, "loose 3, loose 2", held(wire))
	require.False(t, l.leaves(wire, "", 2), "one of B is free, and none of the five")
	require.True(t, l.leaves(wire, "B", 1))
	l.receives([3]any{wire, "1", "B"})
	counts(wire, "B", "5")
	require.Equal(t, "5", l.text(`SELECT TRIM_SCALE(SUM(qty))::text FROM qms_holds WHERE product_id=$1 AND status='ACTIVE'`, wire))
	require.Equal(t, "4", l.text(`SELECT TRIM_SCALE(SUM(h.qty))::text FROM qms_holds h JOIN inventory_lots b ON b.id=h.lot_id WHERE b.lot_number='B' AND h.product_id=$1 AND h.status='ACTIVE'`, wire))
	require.False(t, l.leaves(wire, "B", 2))
	require.True(t, l.leaves(wire, "B", 1))

	// Back into the lot that is on hold as a whole nothing is counted twice, and from there they follow again.
	counts(wire, "B", "0")
	counts(wire, "A", "12")
	require.Equal(t, "0", l.text(`SELECT COALESCE(TRIM_SCALE(SUM(h.qty)),0)::text FROM qms_holds h JOIN inventory_lots b ON b.id=h.lot_id WHERE b.lot_number='B' AND h.product_id=$1 AND h.status='ACTIVE'`, wire))
	counts(wire, "A", "2")
	counts(wire, "B", "10")
	l.receives([3]any{wire, "3", "B"})
	require.False(t, l.leaves(wire, "B", 4))
	require.True(t, l.leaves(wire, "B", 3))
	require.False(t, l.leaves(wire, "", 1))

	// Releasing a part releases the hold that it is of, and nothing of the other.
	parts := l.id(`SELECT COUNT(DISTINCT part_of) FROM qms_holds WHERE product_id=$1 AND status='ACTIVE' AND qty>0`, wire)
	require.EqualValues(t, 2, parts)
	for range 2 {
		part := l.id(`SELECT MIN(id) FROM qms_holds WHERE product_id=$1 AND status='ACTIVE' AND qty>0`, wire)
		l.says(keeper, fmt.Sprintf("/qms/holds/%d/release", part), nil, "released")
		require.Zero(t, l.id(`SELECT COUNT(*) FROM qms_holds WHERE status='ACTIVE' AND (SELECT part_of FROM qms_holds WHERE id=$1) IN (id,part_of)`, part))
	}
	require.True(t, l.leaves(wire, "", 16), "all of it is free")

	// A receipt of goods without a lot: those that are not on hold go into the lot first.
	l.receives([3]any{loose, "4", ""})
	receipt := l.receives([3]any{loose, "10", ""})
	l.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, loose)
	l.says(keeper, "/qms/holds", url.Values{"document": {number(receipt)}, "reason": {"Basah"}}, "The goods are on hold")
	l.receives([3]any{loose, "1", "D"})
	counts(loose, "D", "5")
	require.Equal(t, "none", held(loose))
	counts(loose, "D", "8")
	require.Equal(t, "D 3", held(loose))
	require.False(t, l.leaves(loose, "D", 6))
	require.True(t, l.leaves(loose, "D", 5))
	require.False(t, l.leaves(loose, "", 1))
	require.EqualValues(t, 1, l.id(`SELECT COUNT(*) FROM audit_logs a JOIN qms_holds h ON h.id::text=a.entity_id WHERE a.entity='qms_hold' AND a.action='follow' AND h.reference_module='GRN' AND h.reference_id=$1`, receipt))
	l.says(keeper, fmt.Sprintf("/qms/holds/%d/release", l.id(`SELECT id FROM qms_holds WHERE reference_module='GRN' AND reference_id=$1 AND part_of IS NULL`, receipt)), nil, "released")
	require.Equal(t, "none", held(loose))
	require.True(t, l.leaves(loose, "", 10))
}
