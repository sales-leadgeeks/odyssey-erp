//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAnInvoiceAgreesWithWhatArrived enters what a supplier billed, against an order of ten at
// 1000 with 11% tax, of which six have come.
func TestAnInvoiceAgreesWithWhatArrived(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, supplier := f.company("A")
	other, _, _ := f.company("B")
	clerk, c := f.everything("clerk", company)
	_, boss := f.everything("boss", company)
	_, stranger := f.everything("stranger", other)
	ledger := f.controlAccounts()
	input := ledger["VATIN"]
	warehouse, product := f.warehouse(company, "W"), f.product(company, "P")
	rate := f.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'x',11) RETURNING id`, "T"+f.suffix)
	order := func() int64 {
		id := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, supplier, company)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price,tax_id) VALUES($1,$2,10,1000,$3)`, id, product, rate)
		return id
	}
	receive := func(order int64, quantity string) int64 {
		id := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, supplier, warehouse, company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3::numeric,1000)`, id, product, quantity)
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", id), nil, nil).Code)
		c.do(http.MethodGet, fmt.Sprintf("/procurement/grns/%d", id), nil, nil)
		return id
	}
	status := func(invoice int64) string {
		return f.text(`SELECT i.status||' '||COALESCE((SELECT r.status FROM ap_matching_runs r WHERE r.ap_invoice_id=i.id ORDER BY r.id DESC LIMIT 1),'-') FROM ap_invoices i WHERE i.id=$1`, invoice)
	}
	create := func(kind string, source int64) (invoice int64, page string) {
		_, page = c.tell("/finance/ap/invoices", url.Values{"source_type": {kind}, "source_id": {fmt.Sprint(source)}, "due_date": {"2027-01-31"}})
		return f.id(`SELECT COALESCE(MAX(id),0) FROM ap_invoices WHERE company_id=$1`, company), page
	}
	bill := func(client *sweepClient, invoice int64, document, quantity, price, tax string) (int, string) {
		line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice)
		return client.tell(fmt.Sprintf("/finance/ap/matching/%d", invoice), url.Values{"document_number": {document}, "due_date": {"2027-02-28"}, "line_id": {line}, "quantity:" + line: {quantity}, "unit_price:" + line: {price}, "tax_pct:" + line: {tax}})
	}
	post := func(client *sweepClient, invoice int64) string {
		_, page := client.tell(fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil)
		return page
	}
	decide := func(client *sweepClient, invoice int64, resolution, comment string) string {
		_, page := client.tell(fmt.Sprintf("/finance/ap/exceptions/%d/resolve", f.id(`SELECT MAX(id) FROM ap_exceptions WHERE ap_invoice_id=$1`, invoice)), url.Values{"resolution": {resolution}, "comment": {comment}, "invoice_id": {fmt.Sprint(invoice)}})
		return page
	}

	// Without a policy nobody knows how exact it has to be.
	po := order()
	first := receive(po, "6")
	invoice, page := create("grn", first)
	require.Contains(t, page, "This invoice has not been matched")
	require.Contains(t, post(c, invoice), "has not been matched yet")
	policy := url.Values{"name": {"Exact"}, "from": {time.Now().Format(time.DateOnly)}, "quantity_pct": {"0"}, "price_pct": {"0"}, "tax_pct": {"0"}, "total_amount": {"0"}, "require_receipt": {"1"}}
	f.user("reader", company, "finance.ap.view", "finance.ap.create")
	reader := f.signIn("reader")
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, "/finance/ap/matching-policies", policy, nil).Code)
	for name, value := range map[string]string{"name": " ", "from": "tomorrow", "quantity_pct": "101", "price_pct": "-1", "total_amount": "NaN"} {
		wrong := url.Values{}
		for k, v := range policy {
			wrong[k] = v
		}
		wrong.Set(name, value)
		code, page := c.tell("/finance/ap/matching-policies", wrong)
		require.Equal(t, http.StatusBadRequest, code, name)
		require.Contains(t, page, "Fill in a name")
	}
	_, page = c.tell("/finance/ap/matching-policies", policy)
	require.Contains(t, page, "The policy was saved")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='ap_matching_policy' AND company_id=$1 AND actor_id=$2`, company, clerk))

	// The draft takes what came, at the price and the tax of the order. It waits for somebody.
	require.Equal(t, "P 6.0000 1000.0000 11.00 6660.00", f.text(`SELECT LEFT(l.description,1)||' '||l.quantity||' '||l.unit_price||' '||l.tax_pct||' '||i.total FROM ap_invoices i JOIN ap_invoice_lines l ON l.ap_invoice_id=i.id WHERE i.id=$1`, invoice))
	_, page = bill(c, invoice, "SUP-1", "6", "1000", "11")
	require.Contains(t, page, "It agrees with the order and the receipts")
	require.Equal(t, "DRAFT MATCHED", status(invoice))
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", invoice), nil, nil).Code)
	post(boss, invoice)
	require.Equal(t, "POSTED MATCHED", status(invoice))
	require.Equal(t, []int64{6000, 0, 660, -6660}, []int64{f.balance(ledger["INVENTORY"]), f.balance(ledger["GRIR"]), f.balance(input), f.balance(ledger["AP"])})

	// The supplier bills all ten, though four are missing.
	invoice, _ = create("po", po)
	require.Equal(t, "0", f.text(`SELECT COUNT(*)::text FROM ap_invoices WHERE po_id=$1 AND status='DRAFT'`, po), "nothing that came is left to bill")
	second := receive(po, "2.5")
	invoice, _ = create("po", po)
	require.Equal(t, "2.5000", f.text(`SELECT quantity::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, invoice))
	for name, wrong := range map[string][3]string{"nothing": {"0", "1000", "11"}, "a negative price": {"1", "-1", "11"}, "no number": {"1", "x", "11"}, "a tax of 101%": {"1", "1", "101"}} {
		code, page := bill(c, invoice, "SUP-2", wrong[0], wrong[1], wrong[2])
		require.Equal(t, http.StatusBadRequest, code, name)
		require.Contains(t, page, "Quantities have to be above zero")
		require.Contains(t, page, fmt.Sprintf("value=%q", wrong[1]), "it is still on the page")
	}
	_, page = bill(c, invoice, "SUP-1", "4", "1000", "11")
	require.Contains(t, page, "was entered before")
	code, _ := bill(stranger, invoice, "SUP-9", "4", "1000", "11")
	require.Equal(t, http.StatusNotFound, code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Code)
	_, page = bill(c, invoice, "SUP-2", "4", "1005", "11")
	require.Contains(t, page, "More than has arrived")
	require.Contains(t, page, "Another price than ordered")
	require.Contains(t, post(boss, invoice), "have not been accepted")
	require.Contains(t, decide(c, invoice, "RESOLVED", "mine"), "decided by somebody else")
	bill(boss, invoice, "SUP-2", "5", "1005", "11")
	require.Contains(t, decide(boss, invoice, "RESOLVED", "I changed it"), "decided by somebody else")
	bill(c, invoice, "SUP-2", "4", "1005", "11")
	require.Contains(t, decide(boss, invoice, "RESOLVED", " "), "Give a reason")
	decide(boss, invoice, "REJECTED", "wrong price")
	require.Contains(t, post(boss, invoice), "have not been accepted", "it was rejected")
	bill(c, invoice, "SUP-2", "4", "1000", "11") // corrected, but still too many
	require.Contains(t, post(boss, invoice), "have not been accepted", "a new comparison needs a new decision")
	require.Contains(t, decide(boss, invoice, "RESOLVED", "the rest comes tomorrow"), "the differences were accepted")

	// In the meantime another invoice of the order is posted: the decision was about less.
	third, _ := create("grn", second)
	post(boss, third)
	require.Equal(t, "POSTED MATCHED", status(third))
	require.Contains(t, post(boss, invoice), "match it again")
	require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/ap/matching/%d", invoice), nil, nil).Body.String(), "The order has changed")

	// Two people post two invoices for the same goods at the same time.
	po = order()
	receive(po, "10")
	one, _ := create("po", po)
	two, _ := create("po", po)
	require.NotEqual(t, one, two)
	busy, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM pos WHERE id=$1 FOR UPDATE`, po)
	require.NoError(t, err)
	var both sync.WaitGroup
	for i, id := range []int64{one, two} {
		client := []*sweepClient{c, boss}[i]
		both.Go(func() { client.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil, nil) })
	}
	f.waitForLock()
	require.NoError(t, busy.Rollback(t.Context()))
	both.Wait()
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ap_invoices WHERE po_id=$1 AND status='POSTED'`, po))

	// A policy for the supplier comes first, and may post by itself. It ends with today.
	policy.Set("supplier_id", fmt.Sprint(supplier))
	policy.Set("auto_post", "1")
	policy.Set("price_pct", "1")
	policy.Set("total_amount", "100")
	for range 3 {
		c.do(http.MethodGet, "/finance/ap/matching-policies", nil, nil)
	}
	_, page = c.tell("/finance/ap/matching-policies", policy)
	require.Contains(t, page, "The policy was saved")
	po = order()
	invoice, _ = create("grn", receive(po, "10"))
	require.Equal(t, "POSTED MATCHED", status(invoice))
	mine := f.id(`SELECT MAX(id) FROM ap_matching_policies WHERE company_id=$1`, company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("/finance/ap/matching-policies/%d/end", mine), nil, nil).Code)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ap/matching-policies/%d/end", mine), nil, nil)
	require.Equal(t, time.Now().Format(time.DateOnly), f.text(`SELECT effective_to::text FROM ap_matching_policies WHERE id=$1`, mine))
}
