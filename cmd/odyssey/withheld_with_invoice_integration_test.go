//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withInvoice makes a type of the same rate that is withheld with the invoice.
func (w *withheld) withInvoice() int64 {
	w.t.Helper()
	id := w.id(`INSERT INTO tax_withholding_types(rule_version_id,code,article,recognition_event,rate_bps,name) SELECT rule_version_id,'I'||code,article,'INVOICE',rate_bps,name FROM tax_withholding_types WHERE id=$1 RETURNING id`, w.kind)
	w.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,withholding_type_id) SELECT rule_version_id,code,name,article,id FROM tax_withholding_types WHERE id=$1`, id)
	return id
}

// draft makes an invoice that can be posted, with a type.
func (w *withheld) draft(currency, net, vat string, kind int64) int64 {
	w.t.Helper()
	id := w.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,$4,$5::numeric,$6::numeric,$5::numeric+$6::numeric,'DRAFT',NOW()) RETURNING id`, w.suffix, w.supplier, w.company, currency, net, vat)
	w.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) SELECT id,'MATCHED',total,'POST' FROM ap_invoices WHERE id=$1`, id)
	require.Equal(w.t, http.StatusSeeOther, w.choose(id, kind))
	return id
}

func (w *withheld) choose(bill, kind int64) int {
	return w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/withholding", bill), url.Values{"withholding_type_id": {fmt.Sprint(kind)}}, nil).Code
}

// told is tell after the messages of earlier requests have been shown.
func (w *withheld) told(path string, form url.Values) string {
	w.t.Helper()
	for strings.Contains(w.clerk.do(http.MethodGet, "/finance/ap/invoices", nil, nil).Body.String(), "data-flash-message") {
		continue
	}
	_, body := w.clerk.tell(path, form)
	return body
}

// note posts a debit note and returns the page after it.
func (w *withheld) note(bill int64, net, vat string) string {
	w.t.Helper()
	id := w.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,reason,subtotal,tax_amount,total,created_by) SELECT 'N'||nextval('ap_debit_notes_id_seq')||$1,supplier_id,id,currency,'x',$3::numeric,$4::numeric,$3::numeric+$4::numeric,$5 FROM ap_invoices WHERE id=$2 RETURNING id`, w.suffix, bill, net, vat, w.user)
	return w.told(fmt.Sprintf("/finance/ap/debit-notes/%d/post", id), nil)
}

// balanced checks what has to hold after every step: payables in the ledger are what the invoices and the unused money
// say, and what the tax office is owed agrees with the tax ledger.
func (w *withheld) balanced(unused string) {
	w.t.Helper()
	require.Equal(w.t, "0.00 0.00 "+unused, w.text(`SELECT (l.ap+b.open-c.open)::numeric(18,2)||' '||(l.tax+x.tax)::numeric(18,2)||' '||c.open::numeric(18,2) FROM
		(SELECT COALESCE(SUM(l.debit-l.credit) FILTER (WHERE l.account_id=$2),0) AS ap,COALESCE(SUM(l.debit-l.credit) FILTER (WHERE l.account_id=$3),0) AS tax FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1) l,
		(SELECT COALESCE(SUM(b.balance*COALESCE(i.fx_rate,1)),0) AS open FROM invoice_balances b JOIN ap_invoices i ON i.id=b.id WHERE b.side='ap' AND b.company_id=$1 AND b.status IN ('POSTED','PAID')) b,
		(SELECT COALESCE(SUM(k.open),0) AS open FROM payment_credits k WHERE k.side='ap' AND k.company_id=$1) c,
		(SELECT COALESCE(SUM(tax_amount*sign),0) AS tax FROM tax_ledger_entries WHERE company_id=$1 AND category='PPh23') x`, w.company, w.ledger["AP"], w.tax))
}

// TestTaxWithheldWithTheInvoice: the tax office is owed from the day of the invoice, and the supplier gets the rest.
func TestTaxWithheldWithTheInvoice(t *testing.T) {
	w := newWithheld(t)
	kind := w.withInvoice()
	bill := w.draft("IDR", "1000000", "110000", kind)
	page := fmt.Sprintf("/finance/ap/invoices/%d", bill)
	require.Contains(t, w.clerk.do(http.MethodGet, page, nil, nil).Body.String(), "Withheld when it is posted")
	post := func(id int64) string { return w.told(fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil) }

	// Without all that the record needs, nothing is posted.
	for _, broken := range [][2]string{{`UPDATE suppliers SET tax_id='' WHERE company_id=$1`, `UPDATE suppliers SET tax_id='0123456789012345' WHERE company_id=$1`},
		{`UPDATE tax_account_mappings SET effective_from='2099-01-01' WHERE company_id=$1`, `UPDATE tax_account_mappings SET effective_from='2020-01-01' WHERE company_id=$1`}} {
		w.exec(broken[0], w.company)
		require.Contains(t, post(bill), "The tax to withhold cannot be recorded yet")
		require.Equal(t, "DRAFT -", w.state(bill), broken[0])
		w.exec(broken[1], w.company)
	}
	post(bill)
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(bill))
	require.Equal(t, "AP -1090000 cash 0 tax -20000; 20000 of 1000000, 0", w.books())
	w.balanced("0.00")
	require.Equal(t, "INVOICE 1000000.00 20000.00 0123456789012345", w.text(`SELECT source_event||' '||taxable_base||' '||withheld_amount||' '||supplier_tax_id FROM tax_withholding_records WHERE ap_invoice_id=$1`, bill))
	body := w.clerk.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "Withheld with the invoice")
	require.Contains(t, body, "20.000")
	require.Contains(t, body, "Tax with the invoice")
	require.Contains(t, w.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/payments/new?ap_invoice_id=%d", bill), nil, nil).Body.String(), `value="1090000.00"`)

	// It is no payment that could be reversed, and nothing is left of it to use.
	tax := w.id(`SELECT ap_payment_id FROM ap_payment_allocations WHERE ap_invoice_id=$1`, bill)
	body = w.told(fmt.Sprintf("/finance/ap/payment-reversals/%d", tax), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}})
	require.Contains(t, body, "tax withheld with an invoice, which is changed on the invoice")
	require.NotContains(t, w.clerk.do(http.MethodGet, "/finance/ap/payments", nil, nil).Body.String(), fmt.Sprintf(`/finance/ap/payment-reversals/%d"`, tax))

	// Nothing, then with the payment, then with the invoice again.
	w.choose(bill, 0)
	require.Equal(t, "POSTED 0.00 0.00", w.state(bill))
	require.Equal(t, "AP -1110000 cash 0 tax 0; 0 of 0, 0", w.books())
	w.choose(bill, w.kind)
	require.Equal(t, "20000", w.text(`SELECT due::text FROM ap_invoice_withholding WHERE ap_invoice_id=$1`, bill))
	w.choose(bill, kind)
	w.choose(bill, kind) // twice is once
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(bill))
	require.Equal(t, "AP -1090000 cash 0 tax -20000; 20000 of 1000000, 0", w.books())
	w.balanced("0.00")

	// The half of it is returned, and the rest paid.
	w.note(bill, "500000", "55000")
	require.Equal(t, "AP -545000 cash 0 tax -10000; 10000 of 500000, 0", w.books())
	w.balanced("0.00")
	w.pay(bill, "545000")
	require.Equal(t, "PAID 555000.00 10000.00", w.state(bill))
	require.Equal(t, "AP 0 cash -545000 tax -10000; 10000 of 500000, 0", w.books())
	// And a part of what was paid: the supplier owes the money, and the tax office the tax.
	w.note(bill, "100000", "11000")
	require.Equal(t, "PAID 444000.00 8000.00", w.state(bill))
	require.Equal(t, "AP 109000 cash -545000 tax -8000; 8000 of 400000, 0", w.books())
	w.balanced("109000.00")

	// Voided before anything is paid, it owes nobody anything.
	other := w.draft("IDR", "300000", "0", kind)
	post(other)
	require.Equal(t, "POSTED 6000.00 6000.00", w.state(other))
	w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/void", other), url.Values{"reason": {"wrong"}}, nil)
	require.Equal(t, "VOID 0.00 0.00", w.state(other))
	w.balanced("109000.00")

	// With a payment it is too late to choose it, and to void the invoice.
	late := w.bill("IDR", "200000", "0", 0)
	w.pay(late, "50000")
	body = w.told(fmt.Sprintf("/finance/ap/invoices/%d/withholding", late), url.Values{"withholding_type_id": {fmt.Sprint(kind)}})
	require.Contains(t, body, "cannot be withheld with it any more")
	require.Equal(t, "POSTED 50000.00 0.00", w.state(late))
	begun := w.bill("IDR", "200000", "0", kind)
	w.pay(begun, "50000")
	w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/void", begun), url.Values{"reason": {"wrong"}}, nil)
	require.Equal(t, "POSTED 54000.00 4000.00", w.state(begun), "the tax stays as the invoice does")
	w.balanced("109000.00")

	// A month that was reported stays as it is.
	old := w.bill("IDR", "100000", "0", 0)
	month := w.id(`SELECT id FROM accounting_periods WHERE end_date<date_trunc('month',CURRENT_DATE) ORDER BY end_date DESC,id LIMIT 1`)
	w.exec(`UPDATE ap_invoices SET posted_at=(SELECT start_date+INTERVAL '9 days' FROM accounting_periods WHERE id=$2) WHERE id=$1`, old, month)
	w.exec(`INSERT INTO tax_periods(company_id,accounting_period_id,status,locked_at) VALUES($1,$2,'LOCKED',NOW())`, w.company, month)
	body = w.told(fmt.Sprintf("/finance/ap/invoices/%d/withholding", old), url.Values{"withholding_type_id": {fmt.Sprint(kind)}})
	require.Contains(t, body, "The tax period of this invoice is locked")
	require.Equal(t, "POSTED -", w.state(old))
}

// TestNotesGiveBackTaxOfPayments: money comes off a paid invoice together with the tax that was withheld for it, also
// when the payment is reversed afterwards.
func TestNotesGiveBackTaxOfPayments(t *testing.T) {
	w := newWithheld(t)
	bill := w.bill("IDR", "1000000", "110000", w.kind)
	w.pay(bill, "545000")
	first := w.id(`SELECT MAX(id) FROM ap_payments`)
	w.pay(bill, "545000")
	require.Equal(t, "AP 0 cash -1090000 tax -20000; 20000 of 1000000, 0", w.books())
	w.note(bill, "750000", "82500") // all of the second payment, and half of the first
	require.Equal(t, "PAID 277500.00 5000.00", w.state(bill))
	require.Equal(t, "AP 817500 cash -1090000 tax -5000; 5000 of 250000, 0", w.books())
	w.balanced("817500.00")
	require.Equal(t, "10000 of 500000, 5000 of 250000", w.text(`SELECT string_agg(b.tax_amount::bigint||' of '||b.taxable_base::bigint,', ' ORDER BY b.id) FROM tax_ledger_entries b WHERE b.company_id=$1 AND b.source_type='AP_WITHHOLDING_BACK' AND b.sign=-1`, w.company))
	reverse := func(id int64) {
		w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/payment-reversals/%d", id), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"bounced"}}, nil)
	}
	reverse(first)
	require.Equal(t, "AP 267500 cash -545000 tax 0; 0 of 0, 0", w.books())
	w.balanced("545000.00")
	reverse(first + 1)
	require.Equal(t, "AP -277500 cash 0 tax 0; 0 of 0, 0", w.books())
	w.balanced("0.00")
	require.Equal(t, "POSTED 0.00 0.00", w.state(bill))

	// Tax that an earlier release recorded without a journal stays with its payment.
	old := w.bill("IDR", "100000", "0", 0)
	w.pay(old, "100000")
	w.exec(`INSERT INTO tax_withholding_records(company_id,tax_period_id,ap_invoice_id,ap_payment_id,source_event,withholding_type_id,recognition_date,taxable_base,withheld_amount,supplier_tax_id,source_hash,created_by) SELECT $1,(SELECT MAX(id) FROM tax_periods WHERE company_id=$1),$2,MAX(ap_payment_id),'PAYMENT',$3,CURRENT_DATE,100000,2000,'1','x',$4 FROM ap_payment_allocations WHERE ap_invoice_id=$2`, w.company, old, w.kind, w.user)
	w.exec(`INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,withholding_record_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) SELECT company_id,tax_period_id,'PPh23',id,$2,'AP_PAYMENT_WITHHOLDING',id,recognition_date,taxable_base,withheld_amount,1 FROM tax_withholding_records WHERE ap_invoice_id=$1`, old, w.tax)
	require.Contains(t, w.note(old, "50000", "0"), "An earlier release recorded tax")
}

// TestSuppliersWithoutATaxNumber: more is withheld from them if the rule says how much, and nothing is paid otherwise.
func TestSuppliersWithoutATaxNumber(t *testing.T) {
	w := newWithheld(t)
	bill := w.bill("IDR", "1000000", "0", w.kind)
	refused := func(why string) {
		t.Helper()
		code, body := w.pay(bill, "980000")
		require.Equal(t, http.StatusBadRequest, code, why)
		require.Contains(t, body, "sixteen zeros if there is none, and the rate for that in the rule")
	}
	w.exec(`UPDATE suppliers SET tax_id='0000000000000000' WHERE id=$1`, w.supplier)
	refused("the rule has no rate for them")
	w.exec(`UPDATE tax_withholding_types SET no_tax_id_rate_bps=400 WHERE id=$1`, w.kind)
	w.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, w.supplier)
	refused("nobody has asked for the number yet")
	w.exec(`UPDATE suppliers SET tax_id='0000000000000000' WHERE id=$1`, w.supplier)
	page := w.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/invoices/%d", bill), nil, nil).Body.String()
	require.Contains(t, page, "40.000")
	require.Contains(t, page, ", 4%)")
	w.pay(bill, "960000")
	require.Equal(t, "PAID 1000000.00 40000.00", w.state(bill))
	require.Equal(t, "AP 0 cash -960000 tax -40000; 40000 of 1000000, 0", w.books())
	kind := w.withInvoice()
	w.exec(`UPDATE tax_withholding_types SET no_tax_id_rate_bps=400 WHERE id=$1`, kind)
	require.Equal(t, "POSTED 40000.00 40000.00", w.state(w.bill("IDR", "1000000", "0", kind)))
	zeros := w.bill("IDR", "1000000", "0", kind)
	require.Equal(t, "POSTED 40000.00 40000.00", w.state(zeros))
	w.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, w.supplier)
	require.Contains(t, w.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/invoices/%d", zeros), nil, nil).Body.String(), "40.000,00 (Jasa / Services)", "the rate of today is not the one that was used")
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(w.bill("IDR", "1000000", "0", kind)))
	w.balanced("0.00")

	// People enter it with the supplier.
	form := url.Values{"code": {"TX" + w.suffix}, "name": {"PT Pajak"}, "email": {"x@example.test"}, "tax_id": {"12.345"}, "is_active": {"on"}}
	answer := w.clerk.do(http.MethodPost, "/masterdata/suppliers", form, nil)
	require.Equal(t, http.StatusBadRequest, answer.Code)
	require.Contains(t, answer.Body.String(), "A tax number has 15 or 16 digits")
	require.Contains(t, answer.Body.String(), `value="PT Pajak"`, "what was typed is kept")
	form.Set("tax_id", "01.234.567.8-901.000")
	w.clerk.do(http.MethodPost, "/masterdata/suppliers", form, nil)
	made := w.id(`SELECT id FROM suppliers WHERE code=$1`, "TX"+w.suffix)
	page = fmt.Sprintf("/masterdata/suppliers/%d", made)
	require.Contains(t, w.clerk.do(http.MethodGet, page, nil, nil).Body.String(), "012345678901000")
	require.Contains(t, w.clerk.do(http.MethodGet, page+"/edit", nil, nil).Body.String(), `value="012345678901000"`)
	form.Set("tax_id", "0000000000000000")
	require.Equal(t, http.StatusSeeOther, w.clerk.do(http.MethodPost, page+"/edit", form, nil).Code)
	require.Equal(t, "0000000000000000", w.text(`SELECT tax_id FROM suppliers WHERE id=$1`, made))
}

// TestTaxWithheldWithAForeignInvoice: whole rupiah, at the rate of the invoice.
func TestTaxWithheldWithAForeignInvoice(t *testing.T) {
	w := newWithheld(t)
	kind := w.withInvoice()
	rate := func(value string) {
		w.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
		w.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,$1::numeric,'MANUAL',NOW())`, value)
	}
	rate("10000.37")
	bill := w.bill("USD", "333.33", "0", kind)
	require.Equal(t, "POSTED 6.67 6.67", w.state(bill))
	require.Equal(t, "66702.00", w.text(`SELECT withheld_amount FROM tax_withholding_records WHERE ap_invoice_id=$1`, bill))
	w.balanced("0.00")
	rate("11000.41")
	w.note(bill, "100.01", "0")
	require.Equal(t, "POSTED 4.67 4.67", w.state(bill))
	w.balanced("0.00")
	w.pay(bill, "228.65")
	require.Equal(t, "PAID 233.32 4.67", w.state(bill))
	w.balanced("0.00")
	w.note(bill, "10", "0")
	require.Equal(t, "PAID 223.32 4.47", w.state(bill))
}

// TestWithholdingWaitsForNobody: posting with tax, payments and notes take their locks in the same order, and the ledger
// last.
func TestWithholdingWaitsForNobody(t *testing.T) {
	w := newWithheld(t)
	kind := w.withInvoice()
	const n = 20
	var pays, posts, changes, notes []int64
	for range n {
		pays, posts = append(pays, w.bill("IDR", "100000", "0", 0)), append(posts, w.draft("IDR", "100000", "0", kind))
		changes = append(changes, w.bill("IDR", "100000", "0", kind))
		with, without := w.bill("IDR", "100000", "0", w.kind), w.bill("IDR", "100000", "0", kind)
		w.pay(with, "98000", without, "98000") // one payment for both
		for _, bill := range []int64{with, without} {
			notes = append(notes, w.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,reason,subtotal,total,created_by) SELECT 'N'||nextval('ap_debit_notes_id_seq')||$1,supplier_id,id,currency,'x',50000,50000,$3 FROM ap_invoices WHERE id=$2 RETURNING id`, w.suffix, bill, w.user))
		}
	}
	other := w.id(`INSERT INTO tax_withholding_types(rule_version_id,code,article,recognition_event,rate_bps,name) SELECT rule_version_id,'J'||code,article,'INVOICE',300,name FROM tax_withholding_types WHERE id=$1 RETURNING id`, w.kind)
	w.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,withholding_type_id) SELECT rule_version_id,code,name,article,id FROM tax_withholding_types WHERE id=$1`, other)
	var wg sync.WaitGroup
	run := func(ids []int64, do func(c *sweepClient, id int64) int) {
		c := w.signIn("clerk")
		wg.Go(func() {
			for _, id := range ids {
				assert.Equal(t, http.StatusSeeOther, do(c, id))
			}
		})
	}
	run(pays, func(c *sweepClient, id int64) int {
		return c.do(http.MethodPost, "/finance/ap/payments", url.Values{"amount": {"100000"}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(id)}, "allocation_amount": {"100000"}, "paid_at": {time.Now().Format(time.DateOnly)}}, nil).Code
	})
	run(posts, func(c *sweepClient, id int64) int {
		return c.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil, nil).Code
	})
	run(changes, func(c *sweepClient, id int64) int {
		return c.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/withholding", id), url.Values{"withholding_type_id": {fmt.Sprint(other)}}, nil).Code
	})
	for first := range 2 { // the notes of the two invoices of a payment at once
		var half []int64
		for i := first; i < len(notes); i += 2 {
			half = append(half, notes[i])
		}
		run(half, func(c *sweepClient, id int64) int {
			return c.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/%d/post", id), nil, nil).Code
		})
	}
	wg.Wait()
	of := func(ids []int64, want string) {
		t.Helper()
		require.Equal(t, fmt.Sprintf("%d %s", n, want), w.text(`SELECT COUNT(*)||' '||string_agg(DISTINCT CONCAT_WS(' ',i.status,(SELECT SUM(a.withheld)::bigint FROM ap_payment_allocations a WHERE a.ap_invoice_id=i.id)),', ') FROM ap_invoices i WHERE id=ANY($1)`, ids))
	}
	of(pays, "PAID 0")
	of(posts, "POSTED 2000")
	of(changes, "POSTED 3000")
	require.Equal(t, fmt.Sprintf("%d", 2*n), w.text(`SELECT COUNT(*)::text FROM ap_debit_notes WHERE id=ANY($1) AND status='POSTED'`, notes))
	w.balanced(fmt.Sprintf("%d.00", 2*n*49000))
}

// TestWhoMayWithholdWithAnInvoice: on a posted one it posts, which not everybody may who writes invoices.
func TestWhoMayWithholdWithAnInvoice(t *testing.T) {
	w := newWithheld(t)
	kind := w.withInvoice()
	bill, draft := w.bill("IDR", "1000000", "0", 0), w.draft("IDR", "1000", "0", 0)
	id := w.httpSuite.user("writer", w.company, "finance.ap.view", "finance.ap.create")
	c := w.signIn("writer")
	choose := func(invoice, kind int64) string {
		_, body := c.tell(fmt.Sprintf("/finance/ap/invoices/%d/withholding", invoice), url.Values{"withholding_type_id": {fmt.Sprint(kind)}})
		return body
	}
	require.Contains(t, choose(bill, kind), "ask somebody who may post invoices")
	require.Equal(t, "POSTED -", w.state(bill))
	require.Contains(t, choose(bill, w.kind), "The withholding was saved", "with the payment nothing is posted")
	require.Contains(t, choose(draft, kind), "The withholding was saved")
	w.choose(bill, kind)
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(bill))
	require.Contains(t, choose(bill, 0), "ask somebody who may post invoices")
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(bill))
	require.Equal(t, "0", w.text(`SELECT COUNT(*)::text FROM journal_entries WHERE posted_by=$1`, id))
}

// TestATypeThatHasEnded stays what the page of its invoices proposes, and what held on their day can be chosen.
func TestATypeThatHasEnded(t *testing.T) {
	w := newWithheld(t)
	kind := w.withInvoice()
	version := w.id(`SELECT rule_version_id FROM tax_withholding_types WHERE id=$1`, kind) // that of other tests, too
	defer w.exec(`UPDATE tax_rule_versions SET effective_to=NULL WHERE id=$1`, version)
	bill, plain := w.bill("IDR", "1000000", "0", kind), w.bill("IDR", "1000000", "0", 0)
	w.exec(`UPDATE ap_invoices SET posted_at=posted_at-INTERVAL '1 day' WHERE id=ANY($1)`, []int64{bill, plain})
	w.exec(`UPDATE tax_rule_versions SET effective_to=CURRENT_DATE-1 WHERE id=$1`, version)
	page := func(id int64) string {
		return w.clerk.do(http.MethodGet, fmt.Sprintf("/finance/ap/invoices/%d", id), nil, nil).Body.String()
	}
	require.Contains(t, page(bill), fmt.Sprintf(`value="%d" selected`, kind))
	require.Contains(t, page(plain), fmt.Sprintf(`value="%d">`, kind))
	require.NotContains(t, page(w.draft("IDR", "1", "0", 0)), fmt.Sprintf(`value="%d"`, kind), "today it is over")
	w.choose(bill, kind)
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(bill), "saving the page as it is changes nothing")
	require.Equal(t, http.StatusSeeOther, w.choose(plain, kind))
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(plain))

	// Set by an earlier release, which did not record its tax: choosing it again does.
	old := w.bill("IDR", "1000000", "0", 0)
	w.exec(`UPDATE ap_invoices SET withholding_type_id=$2,posted_at=posted_at-INTERVAL '1 day' WHERE id=$1`, old, kind)
	w.choose(old, kind)
	require.Equal(t, "POSTED 20000.00 20000.00", w.state(old))
	w.balanced("0.00")
}

// TestNotesWithoutVAT: tax is withheld on the amount without VAT, and goes back for that.
func TestNotesWithoutVAT(t *testing.T) {
	w := newWithheld(t)
	for name, kind := range map[string]int64{"with the payment": w.kind, "with the invoice": w.withInvoice()} {
		t.Run(name, func(t *testing.T) {
			bill := w.bill("IDR", "1000000", "110000", kind)
			w.pay(bill, "1090000")
			due := w.bill("IDR", "1000000", "110000", kind)
			w.note(due, "500000", "0")
			require.Equal(t, "610000.00 10000", w.text(`SELECT (total-500000)||' '||COALESCE((SELECT x.due::int FROM ap_invoice_withholding x WHERE x.ap_invoice_id=i.id),(SELECT SUM(a.withheld)::int FROM ap_payment_allocations a WHERE a.ap_invoice_id=i.id)) FROM ap_invoices i WHERE id=$1`, due), "of what the note has left")
			w.pay(due, "600000")
			for _, step := range [][3]string{{"0", "11000", "PAID 1099000.00 20000.00"}, {"500000", "0", "PAID 599000.00 10000.00"}, {"20", "0", "PAID 598980.00 10000.00"}, {"499980", "99000", "PAID 0.00 0.00"}} {
				w.note(bill, step[0], step[1])
				require.Equal(t, step[2], w.state(bill), "%v", step)
			}
		})
	}
	w.balanced(fmt.Sprintf("%d.00", 2*1090000))
	// What rounding has left of the base is no tax.
	bill := w.bill("IDR", "1000000", "0", w.kind)
	w.pay(bill, "980000")
	w.note(bill, "999980", "0")
	require.Equal(t, "PAID 20.00 0.00", w.state(bill))
	w.note(bill, "20", "0")
	require.Equal(t, "PAID 0.00 0.00", w.state(bill))
}

// TestAReversalIsNotBeforeWhatItTakesBack: a payment of last month, a note of today, and the payment reversed on a day of
// last month. That month is as if there had been no payment, and the note belongs to this one.
func TestAReversalIsNotBeforeWhatItTakesBack(t *testing.T) {
	for _, c := range []struct{ side, currency string }{{"ar", "USD"}, {"ap", "USD"}, {"ap", "IDR"}} {
		t.Run(c.side+" "+c.currency, func(t *testing.T) {
			m := newMoneyAround(t, c.side, c.currency)
			last := m.text(`SELECT (date_trunc('month',CURRENT_DATE)-INTERVAL '1 day')::date::text`)
			kind := int64(0)
			if c.currency == "IDR" {
				kind = m.kind
			}
			m.rated(16000)
			invoice := m.post("1000", kind)
			m.rated(15000)
			amount := map[string]string{"USD": "1000", "IDR": "980"}[c.currency]
			payment := m.paid(invoice, amount, amount)
			// Both were in the month before.
			m.exec(`UPDATE `+c.side+`_invoices SET posted_at=$2::date-20 WHERE id=$1`, invoice, last)
			m.exec(`UPDATE `+c.side+`_payments SET paid_at=$2::date-10 WHERE id=$1`, payment, last)
			m.exec(`UPDATE journal_entries SET date=$2::date-10,period_id=ledger_period_of($1,$2::date) WHERE company_id=$1`, m.company, last)
			m.exec(`INSERT INTO tax_periods(company_id,accounting_period_id,status) SELECT $1,a.id,'OPEN' FROM accounting_periods a WHERE $2::date BETWEEN a.start_date AND a.end_date ORDER BY a.id LIMIT 1`, m.company, last)
			require.True(t, m.credited(invoice, "500"))
			require.True(t, m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", c.side, payment), url.Values{"day": {last}, "reason": {"bounced"}}))
			require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM `+c.side+`_payments WHERE reverses_id=$1`, payment))
			control, sign := m.ledger["AR"], 1
			if c.side == "ap" {
				control, sign = m.ledger["AP"], -1
			}
			books := func(day string) string {
				return m.text(`SELECT CONCAT_WS(' ',($4*COALESCE(SUM(l.debit-l.credit) FILTER (WHERE l.account_id=$3),0))::bigint,COALESCE(SUM(l.debit-l.credit) FILTER (WHERE l.account_id IN (SELECT account_id FROM account_mappings WHERE module='FX' AND key LIKE 'fx.realized.%')),0)::bigint,COALESCE(SUM(l.credit-l.debit) FILTER (WHERE l.account_id=$5),0)::bigint)
					FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND e.date<=$2::date`, m.company, day, control, sign, m.tax)
			}
			owed := map[string][2]string{"USD": {"16000000 0 0", "8000000 0 0"}, "IDR": {"1000 0 0", "500 0 0"}}[c.currency]
			require.Equal(t, owed[0], books(last), "nothing was paid, and there was no note yet")
			require.Equal(t, owed[1], books(time.Now().Format(time.DateOnly)))
			if kind != 0 {
				require.Equal(t, "PAYMENT_WITHHOLDING_CANCEL -20 then, WITHHOLDING_BACK_CANCEL 10 today", m.text(`SELECT string_agg(SUBSTR(source_type,4)||' '||(tax_amount*sign)::int||CASE source_date WHEN $2::date THEN ' then' WHEN CURRENT_DATE THEN ' today' ELSE '' END,', ' ORDER BY source_type) FROM tax_ledger_entries WHERE company_id=$1 AND source_type LIKE '%CANCEL'`, m.company, last))
			}
			m.exact("reversed")
		})
	}
}
