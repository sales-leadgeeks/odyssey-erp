//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWhoeverReceivesDoesNotOrder: goods are received with a right of its own, at the price of the order.
func TestWhoeverReceivesDoesNotOrder(t *testing.T) {
	p := newPurchasing(t, "full")
	wire := p.goods(p.company, "wire", "")
	order := p.id(`INSERT INTO pos(number,supplier_id,status,company_id,currency,expected_warehouse_id,expected_date) VALUES($1,$2,'APPROVED',$3,'IDR',$4,CURRENT_DATE) RETURNING id`, "PO/"+p.suffix, p.supplier, p.company, p.warehouse)
	p.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) SELECT $1,id,10,1500 FROM products WHERE sku=$2`, order, wire)
	other, _, _ := p.httpSuite.company("B")
	p.user("store", p.company, "procurement.receive")
	p.user("orders", p.company, "procurement.view", "procurement.edit")
	p.user("elsewhere", other, "procurement.receive")
	store, orders := p.signIn("store"), p.signIn("orders")
	page := func(c *sweepClient, path string) string { return c.do(http.MethodGet, path, nil, nil).Body.String() }
	form := url.Values{"po_id": {fmt.Sprint(order)}, "warehouse_id": {fmt.Sprint(p.warehouse)}, "received_at": {"2026-12-01"}, "product": {wire}, "qty": {"4"}, "unit_cost": {"1"}}

	require.Equal(t, http.StatusForbidden, orders.do(http.MethodPost, "/procurement/grns", form, nil).Code)
	require.NotContains(t, page(orders, "/procurement/grns"), "/procurement/grns/new", "also while there is none")
	require.Contains(t, page(store, "/procurement/grns"), "/procurement/grns/new")
	require.Equal(t, http.StatusForbidden, store.do(http.MethodGet, "/procurement/pos", nil, nil).Code)
	require.Contains(t, page(store, "/"), `href="/procurement/grns"`)
	fresh := page(store, fmt.Sprintf("/procurement/grns/new?po_id=%d", order))
	require.Contains(t, fresh, wire)
	require.NotContains(t, fresh, `name="unit_cost"`)
	require.NotContains(t, fresh, "1500")

	code, made := store.tell("/procurement/grns", form)
	require.Equal(t, http.StatusSeeOther, code, made)
	require.NotContains(t, made, "Unit cost")
	receipt := p.id(`SELECT MAX(id) FROM grns WHERE company_id=$1`, p.company)
	path := fmt.Sprintf("/procurement/grns/%d", receipt)
	require.Equal(t, "4.0000 1500.0000", p.text(`SELECT qty::numeric(18,4)||' '||unit_cost::numeric(18,4) FROM grn_lines WHERE grn_id=$1`, receipt), "the price of the order")
	require.NotContains(t, page(orders, path), path+"/post")
	require.NotContains(t, page(orders, fmt.Sprintf("/procurement/pos/%d", order)), "/procurement/grns/new", "nobody is led to a form that refuses")
	require.NotContains(t, page(orders, "/procurement/grns"), "/procurement/grns/new")
	require.Contains(t, page(orders, fmt.Sprintf("/procurement/grns/new?po_id=%d", order)), "Recording a receipt takes the right")
	require.Contains(t, page(store, "/procurement/grns"), "/procurement/grns/new")
	require.NotContains(t, page(store, "/procurement/grns"), "/procurement/returns")
	require.Contains(t, page(orders, path), "Unit cost")
	require.Equal(t, http.StatusForbidden, orders.do(http.MethodPost, path+"/post", nil, nil).Code)
	require.Equal(t, http.StatusNotFound, p.signIn("elsewhere").do(http.MethodPost, path+"/post", nil, nil).Code)
	require.Equal(t, http.StatusSeeOther, store.do(http.MethodPost, path+"/post", nil, nil).Code)
	require.Equal(t, "POSTED", p.text(`SELECT status FROM grns WHERE id=$1`, receipt))

	// Whoever buys and receives says what the goods cost, as before.
	form.Set("unit_cost", "1600")
	p.buyer.tell("/procurement/grns", form)
	require.Equal(t, "1600.0000", p.text(`SELECT unit_cost::numeric(18,4)::text FROM grn_lines WHERE grn_id=(SELECT MAX(id) FROM grns WHERE company_id=$1)`, p.company))

	// An upgrade takes nothing away.
	role := p.role("old", "procurement.edit")
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000272_receipts_right." + step + ".sql")
		require.NoError(t, err)
		p.exec(string(migration))
	}
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM role_permissions rp JOIN permissions x ON x.id=rp.permission_id WHERE rp.role_id=$1 AND x.name='procurement.receive'`, role))
}

// TestCoreReceivesWithTheRightToOrder, as it was released.
func TestCoreReceivesWithTheRightToOrder(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	f.user("orders", company, "procurement.view", "procurement.edit")
	f.user("store", company, "procurement.receive")
	require.NotEqual(t, http.StatusForbidden, f.signIn("orders").do(http.MethodPost, "/procurement/grns/999999999/post", nil, nil).Code)
	require.Equal(t, http.StatusForbidden, f.signIn("store").do(http.MethodPost, "/procurement/grns/999999999/post", nil, nil).Code)
}
