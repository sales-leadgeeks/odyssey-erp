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

	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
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
		"VATIN":     {"AP ap.invoice.tax_input"},
		"EXPENSE":   {"AP ap.invoice.expense", "AP ap.debit_note.expense"},
	} {
		accounts[name] = f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, name+f.suffix[8:])
		for _, key := range keys {
			var module, k string
			_, err := fmt.Sscan(key, &module, &k)
			require.NoError(f.t, err)
			f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES($1,$2,$3) ON CONFLICT (module, key, company_id) DO UPDATE SET account_id=$3`, module, k, accounts[name])
		}
	}
	return accounts
}

// billsBeforeGoods lets a company post invoices that agree with their order, whether the goods
// have come or not.
func (f *httpSuite) billsBeforeGoods(company int64) {
	f.exec(`INSERT INTO ap_matching_policies(name,company_id,effective_from,require_receipt,auto_post) VALUES('suite',$1,CURRENT_DATE,FALSE,FALSE)`, company)
}

// balance is debit minus credit.
func (f *httpSuite) balance(account int64) int64 {
	return f.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.status='POSTED'`, account)
}

// waitForLock returns once somebody waits for a row that another holds.
func (f *httpSuite) waitForLock() {
	f.t.Helper()
	f.waitForLocks(1)
}

// waitForLocks returns once so many wait for rows that others hold.
func (f *httpSuite) waitForLocks(n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		var waiting int
		err := f.pool.QueryRow(f.t.Context(), `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting)
		return err == nil && waiting >= n
	}, 5*time.Second, 10*time.Millisecond)
}

// hold runs a statement in a transaction that stays open, with its locks, until the function that it returns is called.
func (f *httpSuite) hold(query string, args ...any) (commit func()) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.t.Context())
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(f.t.Context(), query, args...)
	require.NoError(f.t, err)
	return func() { require.NoError(f.t, tx.Commit(f.t.Context())) }
}

// ask sends a form while the test goes on, and gives the page with the answer when it is there.
func ask(c *sweepClient, path string, form url.Values) <-chan string {
	answer := make(chan string, 1)
	go func() {
		_, said := c.tell(path, form)
		answer <- said
	}()
	return answer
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
	require.Contains(t, void(second), "Invoice voided")
	require.Equal(t, "VOID", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1::bigint`, second))
	matches(710, 400)
	require.EqualValues(t, -1000, f.balance(ledger["REVENUE"]))
	require.EqualValues(t, -110, f.balance(ledger["TAX"]))
	require.Contains(t, void(second), "current status")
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
	f.billsBeforeGoods(company)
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
	// Somebody else pays a part while this payment waits for the invoice. It has
	// to look at the balance again.
	other, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = other.Rollback(context.Background()) }()
	_, err = other.Exec(t.Context(), `SELECT 1 FROM ap_invoices WHERE id=$1::bigint FOR UPDATE`, second)
	require.NoError(t, err)
	waiting := make(chan int)
	go func() { waiting <- c.do(http.MethodPost, "/finance/ap/payments", pay(second, "700"), nil).Code }()
	f.waitForLock()
	_, err = other.Exec(t.Context(), `UPDATE ap_payment_allocations SET amount=350 WHERE ap_invoice_id=$1::bigint`, second)
	require.NoError(t, err)
	require.NoError(t, other.Commit(t.Context()))
	require.Equal(t, http.StatusBadRequest, <-waiting)
	f.exec(`UPDATE ap_payment_allocations SET amount=300 WHERE ap_invoice_id=$1::bigint`, second)
	matches(2000, -1000, 700, 300)
	require.Equal(t, 1, f.atOnce("clerk", "/finance/ap/payments", pay(second, "700")), "it can be paid once")
	matches(2000, -1000, 0, 1000)
	require.Equal(t, "PAID", f.text(`SELECT status::text FROM ap_invoices WHERE id=$1::bigint`, second))
}

// TestAnInvoiceSettlesWhereItsGoodsAre: goods are in the books once, whether the
// invoice names the receipt or the order, comes before the goods or after them,
// and whatever currency it is in.
func TestAnInvoiceSettlesWhereItsGoodsAre(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	f.billsBeforeGoods(company)
	warehouse, product := f.warehouse(company, "W"), f.product(company, "P")
	order := func(currency string, service bool) int64 {
		id := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,currency,is_service) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3,$4,$5) RETURNING id`, f.suffix, supplier, company, currency, service)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,4,250)`, id, product)
		return id
	}
	receipt := func(order int64) int64 {
		id := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, supplier, warehouse, company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,4,250)`, id, product)
		return id
	}
	post := func(kind string, id int64) int {
		return c.do(http.MethodPost, fmt.Sprintf("%s/%d/post", kind, id), nil, nil).Code
	}
	const receipts, invoices, notes = "/procurement/grns", "/finance/ap/invoices", "/finance/ap/debit-notes"
	invoice := func(order int64, receipt any) int64 {
		id := f.id(`INSERT INTO ap_invoices(number,supplier_id,grn_id,po_id,company_id,currency,subtotal,total,status,due_at) SELECT 'BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,o.id,$4,o.currency,1000,1000,'DRAFT',NOW() FROM pos o WHERE o.id=$5 RETURNING id`, f.suffix, supplier, receipt, company, order)
		f.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,po_line_id,product_id,description,quantity,unit_price,subtotal,total) SELECT $1,l.id,l.product_id,'x',4,250,1000,1000 FROM po_lines l WHERE l.po_id=$2`, id, order)
		require.Equal(t, http.StatusSeeOther, post(invoices, id))
		require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ap_invoices WHERE id=$1`, id))
		return id
	}
	var before []int64
	books := func() []int64 {
		return []int64{f.balance(ledger["INVENTORY"]), f.balance(ledger["GRIR"]), f.balance(ledger["EXPENSE"]), f.balance(ledger["AP"])}
	}
	changed := func(stock, grir, expense, owed int64) {
		t.Helper()
		now := books()
		require.Equal(t, []int64{stock, grir, expense, owed}, []int64{now[0] - before[0], now[1] - before[1], now[2] - before[2], before[3] - now[3]})
		before = now
	}
	before = books()

	// Received, then invoiced for the order.
	first := order("IDR", false)
	require.Equal(t, http.StatusSeeOther, post(receipts, receipt(first)))
	invoice(first, nil)
	changed(1000, 0, 0, 1000)
	// Invoiced, then received.
	early := order("IDR", false)
	invoice(early, nil)
	changed(0, 1000, 0, 1000)
	require.Equal(t, http.StatusSeeOther, post(receipts, receipt(early)))
	changed(1000, -1000, 0, 0)
	// A service is never received.
	invoice(order("IDR", true), nil)
	changed(0, 0, 1000, 1000)

	// In dollars. Without a rate the receipt has to wait.
	f.exec(`DELETE FROM fx_daily_rates`)
	foreign := order("USD", false)
	arrived := receipt(foreign)
	refused := c.do(http.MethodPost, fmt.Sprintf("%s/%d/post", receipts, arrived), nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Code)
	require.Contains(t, refused.Body.String(), "no exchange rate")
	require.Equal(t, "DRAFT", f.text(`SELECT status FROM grns WHERE id=$1`, arrived))
	changed(0, 0, 0, 0)
	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,16000,'SUITE')`)
	f.exec(`UPDATE inventory_balances SET qty=0, avg_cost=0 WHERE warehouse_id=$1 AND product_id=$2`, warehouse, product)
	require.Equal(t, http.StatusSeeOther, post(receipts, arrived))
	changed(16_000_000, -16_000_000, 0, 0)
	require.Equal(t, "4@4000000", f.text(`SELECT qty::float8||'@'||avg_cost::int FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, warehouse, product))
	require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("%s/%d", receipts, arrived), nil, nil).Body.String(), "16000 (SUITE")
	bill := invoice(foreign, arrived)
	changed(0, 16_000_000, 0, 16_000_000)

	// Half of it goes back, and the note settles that.
	line := f.id(`SELECT id FROM grn_lines WHERE grn_id=$1`, arrived)
	back := f.id(`INSERT INTO goods_return_grns(number,company_id,supplier_id,grn_id,warehouse_id,return_date,status,reason,created_by) VALUES('GR'||$1,$2,$3,$4,$5,CURRENT_DATE,'CONFIRMED','x',$6) RETURNING id`, f.suffix, company, supplier, arrived, warehouse, user)
	f.exec(`INSERT INTO goods_return_grn_lines(goods_return_grn_id,grn_line_id,product_id,quantity_returned,unit_cost) VALUES($1,$2,$3,2,250)`, back, line, product)
	note := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,goods_return_grn_id,currency,reason,subtotal,total,status,created_by) VALUES('DN'||$1,$2,$3,$4,'USD','x',500,500,'DRAFT',$5) RETURNING id`, f.suffix, supplier, bill, back, user)
	f.exec(`DELETE FROM account_mappings WHERE key='ap.debit_note.ap'`)
	post(notes, note)
	require.Equal(t, "DRAFT", f.text(`SELECT status::text FROM ap_debit_notes WHERE id=$1`, note), "it is not saved without its journal")
	changed(0, 0, 0, 0)
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('AP','ap.debit_note.ap',$1)`, ledger["AP"])
	require.Equal(t, http.StatusSeeOther, post(notes, note))
	changed(0, -8_000_000, 0, -8_000_000)

	// An earlier release booked such a receipt as if dollars were rupiah.
	old := order("USD", false)
	unconverted := receipt(old)
	require.Equal(t, http.StatusSeeOther, post(receipts, unconverted))
	f.exec(`UPDATE grns SET fx_rate=NULL WHERE id=$1`, unconverted)
	before = books()
	invoice(old, unconverted)
	changed(16_000_000, 0, 0, 16_000_000)
}

// TestACreditNoteIsNotSavedWithoutItsJournal: once the account is there, it is
// posted at the rate of its invoice.
func TestACreditNoteIsNotSavedWithoutItsJournal(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	product := f.product(company, "P")
	f.exec(`DELETE FROM fx_daily_rates`)
	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,16000,'SUITE')`)
	form := url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {"U" + f.suffix}, "subtotal": {"100"}, "tax_amount": {"0"}, "total": {"100"}, "due_date": {"2027-01-31"}, "currency": {"USD"}}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ar/invoices", form, nil).Code)
	invoice := f.id(`SELECT id FROM ar_invoices WHERE number=$1`, "U"+f.suffix)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", invoice), nil, nil)
	require.EqualValues(t, 1_600_000, f.balance(ledger["AR"]), "posted from a page, at the rate of the day")

	note := f.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,currency,reason,subtotal,total,status,created_by) VALUES('CN'||$1,$2,$3,'USD','x',25,25,'DRAFT',$4) RETURNING id`, f.suffix, customer, invoice, user)
	f.exec(`INSERT INTO ar_credit_note_lines(ar_credit_note_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,'x',1,25,25,25)`, note, product)
	post := func() string {
		c.do(http.MethodPost, fmt.Sprintf("/finance/ar/credit-notes/%d/post", note), nil, nil)
		return f.text(`SELECT status::text||' '||(SELECT COUNT(*) FROM ar_credit_note_allocations WHERE ar_credit_note_id=n.id) FROM ar_credit_notes n WHERE id=$1`, note)
	}
	f.exec(`DELETE FROM account_mappings WHERE key='ar.invoice.revenue'`)
	require.Equal(t, "DRAFT 0", post())
	require.EqualValues(t, 1_600_000, f.balance(ledger["AR"]))
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('AR','ar.invoice.revenue',$1)`, ledger["REVENUE"])
	require.Equal(t, "POSTED 1", post())
	require.EqualValues(t, 1_200_000, f.balance(ledger["AR"]))
}

// TestEveryCompanyUsesTheSharedCalendar: a company that keeps no months of its
// own records money in those of the ledger.
func TestEveryCompanyUsesTheSharedCalendar(t *testing.T) {
	f := newHTTPSuite(t)
	owner, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$1,code,start_date,end_date FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date`, owner)
	today := time.Now().Truncate(24 * time.Hour)
	period, err := banking.OpenPeriod(t.Context(), f.pool, other, today)
	require.NoError(t, err)
	require.Equal(t, f.id(`SELECT id FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date`), period)
}

// taxed gives a company everything that tax documents need.
func (f *httpSuite) taxed(company, user int64) {
	f.t.Helper()
	version := f.id(`SELECT COALESCE(MAX(id),0) FROM tax_rule_versions WHERE rule_kind='VAT'`) // of another test
	if version == 0 {
		version = f.id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,source_url,source_checksum,reviewed_by,reviewed_at,created_by) VALUES('VAT',$1,'2020-01-01','x','x',$2,NOW(),$2) RETURNING id`, "V"+f.suffix, user)
		for _, kind := range []string{"VAT_OUTPUT", "VAT_INPUT"} {
			f.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind) VALUES($1,$2,$2,$2)`, version, kind)
		}
	}
	f.exec(`UPDATE customers SET tax_id='01.234' WHERE company_id=$1`, company)
	f.exec(`UPDATE suppliers SET tax_id='05.678' WHERE company_id=$1`, company)
	f.exec(`INSERT INTO company_tax_identities(company_id,legal_name,npwp,nitku,registered_address,effective_from,created_by) VALUES($1,'x','1','1','x','2020-01-01',$2)`, company, user)
	f.exec(`INSERT INTO tax_invoice_number_ranges(company_id,prefix,range_start,range_end,next_number,effective_from,created_by) VALUES($1,'010.'||$1::bigint||'.',1,999,1,'2020-01-01',$2)`, company, user)
	for _, kind := range []string{"VAT_OUTPUT", "VAT_INPUT"} {
		account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, kind[4:]+f.suffix[8:])
		f.exec(`INSERT INTO tax_account_mappings(company_id,category,account_id,effective_from,created_by) VALUES($1,$2,$3,'2020-01-01',$4)`, company, kind, account, user)
	}
}

// TestAVoidTakesTheTaxDocumentAlong: an invoice and its tax document are
// cancelled together or not at all, and one without a tax document is no error.
func TestAVoidTakesTheTaxDocumentAlong(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	open := func(kind string, id int64) string {
		return c.do(http.MethodGet, fmt.Sprintf("/finance/%s/invoices/%d", kind, id), nil, nil).Body.String()
	}
	press := func(kind string, id int64, action string) string {
		c.do(http.MethodPost, fmt.Sprintf("/finance/%s/invoices/%d/%s", kind, id, action), url.Values{"reason": {"mistake"}}, nil)
		return open(kind, id)
	}
	receivable := func(number string) int64 {
		form := url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {number + f.suffix}, "subtotal": {"1000"}, "tax_amount": {"110"}, "total": {"1110"}, "due_date": {"2027-01-31"}, "currency": {"IDR"}}
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/finance/ar/invoices", form, nil).Code)
		id := f.id(`SELECT id FROM ar_invoices WHERE number=$1`, number+f.suffix)
		open("ar", id)
		require.NotContains(t, press("ar", id, "post"), "unexpected error")
		return id
	}
	payable := func() int64 {
		id := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,'IDR',1000,110,1110,'DRAFT',NOW()) RETURNING id`, f.suffix, supplier, company)
		f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',1110,'POST')`, id)
		require.NotContains(t, press("ap", id, "post"), "unexpected error")
		return id
	}
	// state is the status of the invoice, that of its tax document, what the
	// tax ledger has of it, and whether a record is still to come.
	state := func(kind string, id int64) string {
		table, source := kind+"_invoices", map[string]string{"ar": "AR_INVOICE", "ap": "AP_INVOICE"}[kind]
		return f.text(`SELECT i.status::text||' '||COALESCE((SELECT status FROM v_tax_document_status WHERE source_type=$2 AND source_id=i.id),'none')||' '||
			COALESCE((SELECT SUM(l.tax_amount*l.sign)::int FROM tax_ledger_entries l JOIN tax_documents d ON d.id=l.tax_document_id WHERE d.source_type=$2 AND d.source_id=i.id),0)||' '||
			(SELECT COUNT(*) FROM tax_capture_outbox WHERE source_type=$2 AND source_id=i.id AND completed_at IS NULL) FROM `+table+` i WHERE i.id=$1`, id, source)
	}

	// Without tax settings the invoice is posted, and its record outstanding.
	plain, bill := receivable("A"), payable()
	require.Equal(t, "POSTED none 0 1", state("ar", plain))
	require.Contains(t, press("ar", plain, "void"), "Invoice voided")
	require.Equal(t, "VOID none 0 0", state("ar", plain))
	require.NotContains(t, press("ap", bill, "void"), "unexpected error")
	require.Equal(t, "VOID none 0 0", state("ap", bill))

	waiting := receivable("B")
	f.taxed(company, user)
	require.Contains(t, c.do(http.MethodGet, "/tax", nil, nil).Body.String(), "B"+f.suffix, "listed as outstanding")
	require.NotContains(t, c.do(http.MethodGet, "/tax", nil, nil).Body.String(), "A"+f.suffix)

	sale, purchase := receivable("C"), payable()
	require.Equal(t, "POSTED ISSUED 110 1", state("ar", sale))
	require.Equal(t, "POSTED ISSUED 110 1", state("ap", purchase))
	f.exec(`UPDATE tax_periods SET status='LOCKED', locked_at=NOW(), locked_by=$2 WHERE company_id=$1`, company, user)
	before := f.balance(ledger["AR"])
	require.Contains(t, press("ar", sale, "void"), "tax period of this document is locked")
	require.Contains(t, press("ap", purchase, "void"), "tax period of this document is locked")
	require.Equal(t, "POSTED ISSUED 110 1", state("ar", sale))
	require.Equal(t, "POSTED ISSUED 110 1", state("ap", purchase))
	require.Equal(t, before, f.balance(ledger["AR"]))
	f.exec(`UPDATE tax_periods SET status='OPEN', locked_at=NULL, locked_by=NULL WHERE company_id=$1`, company)
	press("ar", sale, "void")
	press("ap", purchase, "void")
	require.Equal(t, "VOID CANCELLED 0 0", state("ar", sale))
	require.Equal(t, "VOID CANCELLED 0 0", state("ap", purchase))

	// One that was cancelled by hand before does not stand in the way.
	corrected := receivable("D")
	document := f.id(`SELECT id FROM tax_documents WHERE source_type='AR_INVOICE' AND source_id=$1`, corrected)
	c.do(http.MethodPost, fmt.Sprintf("/tax/documents/%d/cancel", document), url.Values{"reason": {"x"}}, nil)
	press("ar", corrected, "void")
	require.Equal(t, "VOID CANCELLED 0 0", state("ar", corrected))

	// The worker finds nothing to do for a voided one, and catches up the rest.
	service := tax.NewService(tax.NewRepository(f.pool), nil)
	f.exec(`UPDATE tax_capture_outbox SET available_at=NOW(), completed_at=CASE WHEN source_type='AR_INVOICE' AND source_id IN (SELECT id FROM ar_invoices WHERE customer_id=$1) THEN NULL ELSE NOW() END`, customer)
	require.NoError(t, service.ProcessPending(t.Context(), 100))
	require.Equal(t, "VOID none 0 0", state("ar", plain))
	require.Equal(t, "POSTED ISSUED 110 0", state("ar", waiting))
}
