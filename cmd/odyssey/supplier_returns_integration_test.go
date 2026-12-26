//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGoodsGoBackToTheSupplier: from the page of a receipt to the stock, the ledger and the debit
// note, never more than is left of it.
func TestGoodsGoBackToTheSupplier(t *testing.T) {
	p := newPurchasing(t, "v0.11-finance")
	ledger := p.controlAccounts()
	loss := p.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "LOSS"+p.suffix[8:])
	for key, account := range map[string]int64{"loss": loss, "gain": loss, "inventory": ledger["INVENTORY"]} {
		p.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('INVENTORY',$1,$2) ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=$2`, "inventory.adjustment."+key, account)
	}
	code := p.goods(p.company, "WIRE", "track_batch=TRUE")
	product := p.id(`SELECT id FROM products WHERE sku=$1`, code)
	order := p.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'APPROVED',$3) RETURNING id`, "PO"+p.suffix, p.supplier, p.company)
	p.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,20,1000)`, order, product)
	receive := func(name, quantity, cost, lot string) (receipt, line int64) {
		receipt = p.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, name+p.suffix, order, p.supplier, p.warehouse, p.company)
		line = p.id(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost,lot_number) VALUES($1,$2,$3::numeric,$4::numeric,$5) RETURNING id`, receipt, product, quantity, cost, lot)
		require.Equal(t, http.StatusSeeOther, p.buyer.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil).Code)
		return receipt, line
	}
	receipt, line := receive("G1", "10", "1000", "L1")
	receive("G2", "10", "3000", "L2") // the stock is worth 2000 each now
	stock := func() string {
		return p.text(`SELECT b.qty::float8||' '||(SELECT STRING_AGG(lot_number||' '||qty_on_hand::float8,',' ORDER BY lot_number) FROM inventory_lots WHERE product_id=$1) FROM inventory_balances b WHERE b.product_id=$1`, product)
	}
	form := fmt.Sprintf("/procurement/grns/%d/return", receipt)
	field := fmt.Sprintf("quantity_%d", line)
	back := func(quantity, reason string) (int, string) {
		return p.buyer.tell(form, url.Values{field: {quantity}, "reason": {reason}, "return_date": {""}})
	}
	p.buyer.quiet()
	page := p.buyer.do(http.MethodGet, fmt.Sprintf("/procurement/grns/%d", receipt), nil, nil).Body.String()
	require.Contains(t, page, form)
	page = p.buyer.do(http.MethodGet, form, nil, nil).Body.String()
	require.Contains(t, page, `max="10"`)
	require.Contains(t, page, "<td>L1</td>")
	for _, wrong := range []struct{ quantity, reason, text string }{{"4", " ", "Say why the goods go back"}, {"", "broken", "at least one item"}, {"11", "broken", "More than is left"}, {"-1", "broken", "at least one item"}, {"x", "broken", "plain number"}} {
		code, page := back(wrong.quantity, wrong.reason)
		require.Equal(t, http.StatusBadRequest, code, wrong.quantity)
		require.Contains(t, page, wrong.text)
		require.Contains(t, page, fmt.Sprintf("value=%q", wrong.quantity), "it is still on the page")
	}
	_, page = back("4", "broken")
	require.Contains(t, page, "confirm it when the goods leave")
	first := p.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, p.company)
	_, page = back("7", "broken")
	require.Contains(t, page, "More than is left", "the other return counts before it is confirmed")
	require.Equal(t, "20 L1 10,L2 10", stock())

	path := fmt.Sprintf("/procurement/returns/%d", first)
	other, _, _ := p.httpSuite.company("B")
	_, stranger := p.everything("stranger", other)
	p.user("reader", p.company, "procurement.view")
	reader := p.signIn("reader")
	require.Equal(t, http.StatusOK, reader.do(http.MethodGet, path, nil, nil).Code)
	require.NotContains(t, reader.do(http.MethodGet, path, nil, nil).Body.String(), path+"/confirm")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, path, nil, nil).Code)
	require.NotContains(t, stranger.do(http.MethodGet, "/procurement/returns", nil, nil).Body.String(), path)
	for _, c := range []*sweepClient{stranger, reader} {
		for _, action := range []string{path + "/confirm", path + "/cancel", form} {
			assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, c.do(http.MethodPost, action, url.Values{field: {"1"}, "reason": {"x"}}, nil).Code, action)
		}
	}

	// The goods leave: the lot of the receipt, at the average cost. The receipt had credited its
	// own cost to goods received and not invoiced; the difference is a loss.
	grir, goods := p.balance(ledger["GRIR"]), p.balance(ledger["INVENTORY"])
	p.atOnce("buyer", path+"/confirm", nil) // both are answered with the page of the return
	require.Equal(t, "16 L1 6,L2 10", stock())
	require.Equal(t, []int64{4000, -8000, 4000}, []int64{p.balance(ledger["GRIR"]) - grir, p.balance(ledger["INVENTORY"]) - goods, p.balance(loss)})
	page = p.buyer.do(http.MethodGet, path, nil, nil).Body.String()
	require.Contains(t, page, "Sudah keluar / Has left")
	require.Contains(t, page, "<td>L1</td>")
	require.NotContains(t, page, path+"/confirm")
	p.buyer.quiet()
	_, page = p.buyer.tell(path+"/cancel", nil)
	require.Contains(t, page, "no longer in a state that allows this")
	require.Contains(t, p.buyer.do(http.MethodGet, "/procurement/returns?status=CONFIRMED&search="+p.suffix, nil, nil).Body.String(), path)

	// One that is given up leaves its goods for another.
	back("6", "late")
	second := p.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, p.company)
	_, page = p.buyer.tell(fmt.Sprintf("/procurement/returns/%d/cancel", second), nil)
	require.Contains(t, page, "The return was cancelled")
	require.Contains(t, p.buyer.do(http.MethodGet, form, nil, nil).Body.String(), `max="6"`)
	require.Equal(t, "16 L1 6,L2 10", stock())

	// The supplier billed all ten: the page of the return makes the debit note, once.
	invoice := p.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,po_id,grn_id,currency,subtotal,total,status,due_at,posted_at) VALUES($1,$2,$3,$4,$5,'IDR',10000,10000,'POSTED',NOW(),NOW()) RETURNING id`, "B"+p.suffix, p.supplier, p.company, order, receipt)
	p.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,grn_line_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,$3,'x',10,1000,10000,10000)`, invoice, line, product)
	credit := fmt.Sprintf("/finance/ap/debit-notes/from-return/%d", first)
	require.Contains(t, p.buyer.do(http.MethodGet, path, nil, nil).Body.String(), credit)
	p.buyer.do(http.MethodPost, credit, nil, nil)
	p.buyer.do(http.MethodPost, credit, nil, nil)
	require.Equal(t, "1 4000.00", p.text(`SELECT COUNT(*)||' '||SUM(total)::numeric(18,2) FROM ap_debit_notes WHERE goods_return_grn_id=$1`, first))
	require.Contains(t, p.buyer.do(http.MethodGet, path, nil, nil).Body.String(), "/finance/ap/debit-notes/")

	// What went back can come again, and no more than that.
	still := fmt.Sprintf("/procurement/grns/new?po_id=%d", order)
	require.Contains(t, p.buyer.do(http.MethodGet, still, nil, nil).Body.String(), `value="4.0000"`)
	again := url.Values{"po_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(p.warehouse)}, "product": {code}, "qty": {"5"}, "unit_cost": {"1000"}, "lot_number": {"L3"}}
	require.Equal(t, http.StatusBadRequest, p.buyer.do(http.MethodPost, "/procurement/grns", again, nil).Code)
	again.Set("qty", "4")
	require.Equal(t, http.StatusSeeOther, p.buyer.do(http.MethodPost, "/procurement/grns", again, nil).Code)
	p.exec(`DELETE FROM grn_lines WHERE grn_id=(SELECT MAX(id) FROM grns WHERE po_id=$1)`, order)

	// Two people see that six are left, and each sends back five.
	for _, day := range []string{"1999-01-01", "2099-01-01"} {
		_, page = p.buyer.tell(form, url.Values{field: {"1"}, "reason": {"late"}, "return_date": {day}})
		require.Contains(t, page, "between the day of the receipt and today")
	}
	hold, err := p.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(t.Context()) }()
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM grn_lines WHERE id=$1 FOR UPDATE`, line)
	require.NoError(t, err)
	var people sync.WaitGroup
	for range 2 {
		people.Go(func() { back("5", "both") })
	}
	require.Eventually(t, func() bool {
		return p.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, hold.Commit(t.Context()))
	people.Wait()
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM goods_return_grns WHERE reason='both'`))

	// A receipt of an earlier release has another movement; its line knows the cost.
	p.exec(`UPDATE inventory_tx SET code='GRN-OLD'||id WHERE code=$1`, fmt.Sprintf("GRN-%d-%d", receipt, line))
	grir = p.balance(ledger["GRIR"])
	p.buyer.do(http.MethodPost, fmt.Sprintf("/procurement/returns/%d/confirm", p.id(`SELECT id FROM goods_return_grns WHERE reason='both'`)), nil, nil)
	require.EqualValues(t, 5000, p.balance(ledger["GRIR"])-grir)

	// Goods that were sold cannot go back.
	p.exec(`UPDATE inventory_balances SET qty=0.5 WHERE product_id=$1`, product)
	back("1", "late")
	third := p.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, p.company)
	p.buyer.do(http.MethodPost, fmt.Sprintf("/procurement/returns/%d/confirm", third), nil, nil)
	require.Equal(t, "DRAFT", p.text(`SELECT status::text FROM goods_return_grns WHERE id=$1`, third))

	core := newPurchasing(t, "v0.10-core")
	require.Equal(t, http.StatusNotFound, core.buyer.do(http.MethodGet, "/procurement/returns", nil, nil).Code)
}
