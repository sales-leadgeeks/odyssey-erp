//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// controlAccounts gives the postings of receivables and payables accounts of
// their own, so that their balances can be compared with the documents. The
// mappings are the installation's; the suite has a database for itself.
func (f *httpSuite) controlAccounts() map[string]int64 {
	accounts := map[string]int64{}
	for name, keys := range map[string][]string{
		"AR":        {"AR ar.invoice.ar", "AR ar.payment.ar"},
		"REVENUE":   {"AR ar.invoice.revenue"},
		"TAX":       {"AR ar.invoice.tax"},
		"CASH":      {"AR ar.payment.cash", "AP ap.payment.cash"},
		"AP":        {"AP ap.invoice.ap", "AP ap.payment.ap", "AP ap.debit_note.ap"},
		"INVENTORY": {"GRN grn.inventory", "AP ap.invoice.inventory"},
		"GRIR":      {"GRN grn.grir"},
	} {
		accounts[name] = f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, name+f.suffix[8:])
		for _, key := range keys {
			var module, k string
			_, err := fmt.Sscan(key, &module, &k)
			require.NoError(f.t, err)
			f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES($1,$2,$3) ON CONFLICT (module,key) DO UPDATE SET account_id=$3`, module, k, accounts[name])
		}
	}
	return accounts
}

// balance is debit minus credit.
func (f *httpSuite) balance(account int64) int64 {
	return f.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.status='POSTED'`, account)
}

// atOnce sends the same request from two sessions at the same time and returns
// how many were accepted.
func (f *httpSuite) atOnce(user, path string, form url.Values) int {
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		client := f.signIn(user)
		copied := url.Values{}
		for k, v := range form {
			copied[k] = v
		}
		wg.Go(func() { codes[i] = client.do(http.MethodPost, path, copied, nil).Code })
	}
	wg.Wait()
	accepted := 0
	for _, code := range codes {
		require.NotEqual(f.t, http.StatusInternalServerError, code)
		if code == http.StatusSeeOther {
			accepted++
		}
	}
	return accepted
}

// TestReceivablesMatchTheirControlAccount follows invoices through payment and
// voiding, and compares what customers owe with the ledger after each step.
func TestReceivablesMatchTheirControlAccount(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	_, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	matches := func(owed, cash int64) {
		t.Helper()
		require.EqualValues(t, owed, f.id(`SELECT COALESCE(SUM(i.total-COALESCE((SELECT SUM(amount) FROM ar_payment_allocations WHERE ar_invoice_id=i.id),0)),0)::bigint FROM ar_invoices i WHERE i.customer_id=$1 AND i.status IN ('POSTED','PAID')`, customer))
		require.Equal(t, owed, f.balance(ledger["AR"]))
		require.Equal(t, cash, f.balance(ledger["CASH"]))
	}
	// A browser loads the page after each step, and with it the message.
	press := func(id, action string, form url.Values) string {
		c.do(http.MethodPost, "/finance/ar/invoices/"+id+action, form, nil)
		return c.do(http.MethodGet, "/finance/ar/invoices/"+id, nil, nil).Body.String()
	}
	invoice := func(number string) string {
		form := url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {number + f.suffix}, "subtotal": {"1000"}, "tax_amount": {"110"}, "total": {"1110"}, "due_date": {"2027-01-31"}, "currency": {"IDR"}}
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ar/invoices", form, nil).Code)
		id := fmt.Sprint(f.id(`SELECT id FROM ar_invoices WHERE number=$1`, number+f.suffix))
		c.do(http.MethodGet, "/finance/ar/invoices/"+id, nil, nil)
		press(id, "/post", nil)
		return id
	}
	pay := func(invoice, amount string) url.Values {
		return url.Values{"ar_invoice_id": {invoice}, "amount": {amount}, "paid_at": {time.Now().Format("2006-01-02")}, "method": {"TRANSFER"}}
	}
	void := func(invoice string) string { return press(invoice, "/void", url.Values{"reason": {"mistake"}}) }
	first, second := invoice("A"), invoice("B")
	matches(2220, 0)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ar/payments", pay(first, "400"), nil).Code)
	matches(1820, 400)
	c.do(http.MethodGet, "/finance/ar/payments", nil, nil)
	require.Contains(t, void(first), "cannot be voided")
	require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1::bigint`, first), "it has a payment")
	void(second)
	require.Equal(t, "VOID", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1::bigint`, second))
	matches(710, 400)
	require.EqualValues(t, -1000, f.balance(ledger["REVENUE"]))
	require.EqualValues(t, -110, f.balance(ledger["TAX"]))
	void(second)
	matches(710, 400)

	require.Equal(t, 1, f.atOnce("clerk", "/finance/ar/payments", pay(first, "710")), "it can be paid once")
	matches(0, 1110)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='ar_invoice' AND action='void' AND entity_id=$1`, second))

	// Without an account the payment is not saved either.
	third := invoice("C")
	f.exec(`DELETE FROM account_mappings WHERE key='ar.payment.cash'`)
	w := c.do(http.MethodPost, "/finance/ar/payments", pay(third, "5"), nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "not set up yet")
	matches(1110, 1110)
}

// TestPayablesMatchTheirControlAccount follows received goods to their payment.
// Stock is debited once, by the receipt, and the invoice clears what was
// received and not invoiced.
func TestPayablesMatchTheirControlAccount(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	_, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	warehouse, product := f.warehouse(company, "W"), f.product(company, "P")
	matches := func(stock, grir, owed, cash int64) {
		t.Helper()
		require.Equal(t, []int64{stock, grir, -owed, -cash}, []int64{f.balance(ledger["INVENTORY"]), f.balance(ledger["GRIR"]), f.balance(ledger["AP"]), f.balance(ledger["CASH"])})
		require.EqualValues(t, owed, f.id(`SELECT COALESCE(SUM(i.total-COALESCE((SELECT SUM(amount) FROM ap_payment_allocations WHERE ap_invoice_id=i.id),0)),0)::bigint FROM ap_invoices i WHERE i.supplier_id=$1 AND i.status IN ('POSTED','PAID')`, supplier))
	}
	invoice := func(received bool) string {
		order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, supplier, company)
		orderLine := f.id(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,4,250) RETURNING id`, order, product)
		receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, supplier, warehouse, company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,4,250)`, receipt, product)
		if received {
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil).Code)
			c.do(http.MethodGet, fmt.Sprintf("/procurement/grns/%d", receipt), nil, nil)
		} else {
			f.exec(`UPDATE grns SET status='POSTED' WHERE id=$1`, receipt) // as an earlier release left it, without a journal
		}
		id := f.id(`INSERT INTO ap_invoices(number,supplier_id,grn_id,po_id,company_id,currency,subtotal,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,$4,$5,'IDR',1000,1000,'DRAFT',NOW()) RETURNING id`, f.suffix, supplier, receipt, order, company)
		f.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,po_line_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,$3,'x',4,250,1000,1000)`, id, orderLine, product)
		f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',1000,'POST')`, id)
		return fmt.Sprint(id)
	}
	press := func(id, action string, form url.Values) string {
		c.do(http.MethodPost, "/finance/ap/invoices/"+id+action, form, nil)
		return c.do(http.MethodGet, "/finance/ap/invoices/"+id, nil, nil).Body.String()
	}
	pay := func(invoice, amount string) url.Values {
		return url.Values{"supplier_id": {fmt.Sprint(supplier)}, "amount": {amount}, "paid_at": {time.Now().Format("2006-01-02")}, "method": {"TRANSFER"}, "ap_invoice_id": {invoice}, "allocation_amount": {amount}}
	}
	first := invoice(true)
	matches(1000, -1000, 0, 0)
	press(first, "/post", nil)
	matches(1000, 0, 1000, 0)
	press(first, "/void", url.Values{"reason": {"mistake"}})
	matches(1000, -1000, 0, 0)

	second := invoice(false)
	matches(1000, -1000, 0, 0)
	press(second, "/post", nil)
	matches(2000, -1000, 1000, 0)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ap/payments", pay(second, "300"), nil).Code)
	matches(2000, -1000, 700, 300)
	c.do(http.MethodGet, "/finance/ap/payments", nil, nil)
	require.Contains(t, press(second, "/void", url.Values{"reason": {"mistake"}}), "cannot be voided")
	require.Equal(t, 1, f.atOnce("clerk", "/finance/ap/payments", pay(second, "700")), "it can be paid once")
	matches(2000, -1000, 0, 1000)
	require.Equal(t, "PAID", f.text(`SELECT status::text FROM ap_invoices WHERE id=$1::bigint`, second))
}
