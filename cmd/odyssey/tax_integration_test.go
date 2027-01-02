//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// TestTaxOfForeignInvoicesIsInRupiah: at the rate of the invoice, for its notes too, and the
// recap agrees with the ledger although that has cents.
func TestTaxOfForeignInvoicesIsInRupiah(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	user, c := f.everything("clerk", company)
	ledger := f.controlAccounts()
	f.taxed(company, user)
	f.exec(`UPDATE tax_account_mappings SET account_id=CASE category WHEN 'VAT_OUTPUT' THEN $2::bigint ELSE $3::bigint END WHERE company_id=$1`, company, ledger["TAX"], ledger["VATIN"])
	f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,15123.45,'MANUAL')`)
	service := tax.NewService(tax.NewRepository(f.pool), nil)
	sell := func(number, currency, net, vat, total string) int64 {
		c.do(http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {number + f.suffix}, "subtotal": {net}, "tax_amount": {vat}, "total": {total}, "due_date": {"2027-01-31"}, "currency": {currency}}, nil)
		id := f.id(`SELECT id FROM ar_invoices WHERE number=$1`, number+f.suffix)
		c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil, nil)
		require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1`, id))
		return id
	}
	document := func(source string, id int64) string {
		return f.text(`SELECT CONCAT_WS(' ',d.taxable_base::bigint,d.vat_amount::bigint,d.gross_amount::bigint,l.tax_amount::bigint) FROM v_tax_document_status d JOIN tax_ledger_entries l ON l.tax_document_id=d.id AND l.source_type=d.source_type WHERE d.source_type=$1 AND d.source_id=$2`, source, id)
	}
	recap := func() (lines string) {
		period := f.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, company)
		all, err := service.Recap(t.Context(), company, period)
		require.NoError(t, err)
		for _, l := range all {
			lines += fmt.Sprintf("%s %d %d %d %d;", l.Category, l.TaxAmount, l.GLAmount, l.Difference, l.Other)
		}
		return lines
	}

	dollars := sell("USD", "USD", "1000", "110", "1110")
	require.Equal(t, "15123450 1663580 16787030 1663580", document("AR_INVOICE", dollars))
	require.Equal(t, "15123450.00 1663580.00", f.text(`SELECT faktur_taxable_base||' '||faktur_vat_amount FROM ar_invoices WHERE id=$1`, dollars))
	for i := range 4 { // the ledger has 146,667.40 for them, and four documents of 36,667 are 146,668
		sell(fmt.Sprint("CENT", i), "IDR", "333335", "36666.85", "370001.85")
	}
	note := f.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,reason,currency,subtotal,tax_amount,total,created_by) VALUES('CN'||$1,$2,$3,'x','USD',100,11,111,$4) RETURNING id`, f.suffix, customer, dollars, user)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ar/credit-notes/%d/post", note), nil, nil)
	require.Equal(t, "1512345 166358 1678703 166358", document("AR_CREDIT_NOTE", note))
	bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,due_at) VALUES('BILL'||$1,$2,$3,'USD',10,1.1,11.1,'DRAFT',NOW()) RETURNING id`, f.suffix, supplier, company)
	f.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',11.1,'POST')`, bill)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", bill), nil, nil)
	require.Equal(t, "151235 16636 167870 16636", document("AP_INVOICE", bill))
	vat := 1663580 + 4*36667 - 166358
	require.Equal(t, fmt.Sprintf("VAT_INPUT 16636 16636 0 0;VAT_OUTPUT %d %d 0 0;", vat, vat), recap())

	// Paying the tax office moves the account, and is no tax of a document.
	f.exec(`WITH j AS (INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT period_id,date,'MANUAL','x',company_id FROM journal_entries WHERE company_id=$1 LIMIT 1 RETURNING id)
		INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT id,$2::bigint,500,0 FROM j UNION ALL SELECT id,$3::bigint,0,500 FROM j`, company, ledger["TAX"], ledger["AR"])
	require.Contains(t, recap(), fmt.Sprintf("VAT_OUTPUT %d %d 0 -500;", vat, vat))

	// What was recorded last month is taken back in the period of today, as in the ledger.
	f.exec(`INSERT INTO accounting_periods(name,start_date,end_date,status) SELECT 'Last '||$1,date_trunc('month',CURRENT_DATE)-INTERVAL '1 month',date_trunc('month',CURRENT_DATE)-INTERVAL '1 day','OPEN' WHERE NOT EXISTS (SELECT 1 FROM accounting_periods WHERE start_date<=CURRENT_DATE-INTERVAL '1 month' AND end_date>=CURRENT_DATE-INTERVAL '1 month')`, f.suffix)
	old := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,tax_amount,total,status,due_at,posted_at) VALUES('OLD'||$1,$2,'IDR',1000,110,1110,'POSTED',NOW(),NOW()-INTERVAL '1 month') RETURNING id`, f.suffix, customer)
	require.NoError(t, service.RecordARInvoice(t.Context(), company, old, user))
	c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/void", old), url.Values{"reason": {"x"}}, nil)
	require.Equal(t, "AR_INVOICE true,AR_INVOICE_CANCEL false", f.text(`SELECT STRING_AGG(l.source_type||' '||(p.end_date<CURRENT_DATE),',' ORDER BY l.id) FROM tax_ledger_entries l JOIN tax_documents d ON d.id=l.tax_document_id JOIN tax_periods t ON t.id=l.tax_period_id JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE d.source_type='AR_INVOICE' AND d.source_id=$1`, old))

	// A period is locked once it is over, both agree, and every document has a tax record; that
	// cannot be undone.
	require.Contains(t, c.do(http.MethodGet, "/tax", nil, nil).Body.String(), "Other movements")
	lock := func(period int64) string {
		c.quiet()
		c.quiet()
		c.quiet()
		_, page := c.tell(fmt.Sprintf("/tax/periods/%d/lock", period), nil)
		return page
	}
	last := f.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date<CURRENT_DATE`, company)
	require.Contains(t, lock(last), "does not agree", "the old invoice has no journal")
	f.exec(`WITH j AS (INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT period_id,CURRENT_DATE-INTERVAL '1 month','AR.INVOICE','x',company_id FROM journal_entries WHERE company_id=$1 LIMIT 1 RETURNING id)
		INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT id,$2::bigint,0,110 FROM j UNION ALL SELECT id,$3::bigint,110,0 FROM j`, company, ledger["TAX"], ledger["AR"])
	abroad := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('EXPORT'||$1,$2,'IDR',5000,5000,'POSTED',NOW(),NOW()-INTERVAL '1 month') RETURNING id`, f.suffix, customer)
	require.Contains(t, lock(last), "has documents without a tax record")
	require.NoError(t, service.RecordARInvoice(t.Context(), company, abroad, user))
	till := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT period_id,CURRENT_DATE-INTERVAL '1 month','POS.SALE','x',company_id FROM journal_entries WHERE company_id=$1 LIMIT 1 RETURNING id`, company)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,0,11),($1,$3,11,0)`, till, ledger["TAX"], ledger["CASH"])
	require.Contains(t, lock(last), "does not agree", "sales at the till have no tax document yet")
	f.exec(`DELETE FROM journal_entries WHERE id=$1`, till)
	require.Contains(t, lock(last), "Tax period locked")
	current := f.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, company)
	require.ErrorIs(t, tax.NewRepository(f.pool).LockPeriod(t.Context(), company, current, user), tax.ErrPeriodNotOver)

	// What is cancelled cannot be replaced, or the tax would go back twice.
	cancelled := f.id(`SELECT id FROM tax_documents WHERE source_type='AR_INVOICE' AND source_id=$1`, old)
	require.ErrorIs(t, service.Replace(t.Context(), company, cancelled, cancelled-1, user, "x"), tax.ErrNotIssued)
	require.ErrorIs(t, service.Cancel(t.Context(), company, cancelled, user, "x"), tax.ErrNotIssued)
}

// withholding sets up what a company withholds from payments for services, on an account, and
// returns the type. Rules are the installation's: tests share the version.
func (f *httpSuite) withholding(company, user, account, bps int64) int64 {
	f.t.Helper()
	version := f.id(`SELECT COALESCE(MAX(id),0) FROM tax_rule_versions WHERE rule_kind='WITHHOLDING' AND reviewed_at IS NOT NULL AND effective_from<=CURRENT_DATE-90 AND (effective_to IS NULL OR effective_to>=CURRENT_DATE)`)
	if version == 0 {
		version = f.id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,source_url,source_checksum,reviewed_by,reviewed_at,created_by) VALUES('WITHHOLDING',$1,'2020-01-01','x','x',$2,NOW(),$2) RETURNING id`, "W"+f.suffix, user)
	}
	code := fmt.Sprintf("SRV%d-%s", bps, f.suffix)
	kind := f.id(`INSERT INTO tax_withholding_types(rule_version_id,code,article,recognition_event,rate_bps,name) VALUES($1,$2,'PPh23','PAYMENT',$3,'Jasa / Services') RETURNING id`, version, code, bps)
	f.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,withholding_type_id) VALUES($1,$2,'x','PPh23',$3)`, version, code, kind)
	f.exec(`INSERT INTO tax_account_mappings(company_id,category,account_id,effective_from,created_by) VALUES($1,'PPh23',$2,'2020-01-01',$3)`, company, account, user)
	return kind
}

// withheld is a company that withholds two percent from what it pays for services.
type withheld struct {
	*httpSuite
	company, supplier, user, kind, tax int64
	clerk                              *sweepClient
	ledger                             map[string]int64
}

func newWithheld(t *testing.T) *withheld { return newWithheldFor(t, "full") }

func newWithheldFor(t *testing.T, profile string) *withheld {
	w := &withheld{httpSuite: newHTTPSuiteFor(t, profile)}
	w.company, _, w.supplier = w.httpSuite.company("A")
	w.user, w.clerk = w.everything("clerk", w.company)
	w.ledger = w.controlAccounts()
	w.tax = w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, "PPH"+w.suffix[8:])
	w.kind = w.withholding(w.company, w.user, w.tax, 200)
	w.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, w.supplier)
	fx := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "FX"+w.suffix[8:])
	w.mapping("FX", "fx.realized.gain", fx)
	w.mapping("FX", "fx.realized.loss", fx)
	return w
}

// bill makes a posted invoice, from which the tax is withheld if a type is given.
func (w *withheld) bill(currency, net, vat string, kind int64) int64 {
	w.t.Helper()
	id := w.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,tax_amount,total,status,due_at) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2,$3,$4,$5::numeric,$6::numeric,$5::numeric+$6::numeric,'DRAFT',NOW()) RETURNING id`, w.suffix, w.supplier, w.company, currency, net, vat)
	w.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) SELECT id,'MATCHED',total,'POST' FROM ap_invoices WHERE id=$1`, id)
	w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/post", id), nil, nil)
	if kind != 0 {
		w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/withholding", id), url.Values{"withholding_type_id": {fmt.Sprint(kind)}}, nil)
	}
	require.Equal(w.t, fmt.Sprintf("POSTED %d", kind), w.text(`SELECT status||' '||COALESCE(withholding_type_id,0) FROM ap_invoices WHERE id=$1`, id))
	return id
}

// pay pays invoices, given as id and amount, and returns the page after it.
func (w *withheld) pay(rows ...any) (int, string) {
	form := url.Values{"method": {"TRANSFER"}, "paid_at": {time.Now().Format(time.DateOnly)}}
	total := 0.0
	for i := 0; i < len(rows); i += 2 {
		form.Add("ap_invoice_id", fmt.Sprint(rows[i]))
		form.Add("allocation_amount", fmt.Sprint(rows[i+1]))
		amount, err := strconv.ParseFloat(fmt.Sprint(rows[i+1]), 64)
		require.NoError(w.t, err)
		total += amount
	}
	form.Set("amount", strconv.FormatFloat(total, 'f', 2, 64))
	return w.clerk.tell("/finance/ap/payments", form)
}

// state is the status of an invoice, what settled it and what of that was withheld.
func (w *withheld) state(invoice int64) string {
	return w.text(`SELECT status||' '||COALESCE((SELECT SUM(amount)::numeric(18,2)||' '||SUM(withheld)::numeric(18,2) FROM ap_payment_allocations WHERE ap_invoice_id=i.id),'-') FROM ap_invoices i WHERE id=$1`, invoice)
}

// books is what the ledger has of payables, money and withheld tax, and the recap of the tax.
func (w *withheld) books() string {
	period := w.id(`SELECT COALESCE(MAX(t.id),0) FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, w.company)
	recap, err := tax.NewRepository(w.pool).Recap(w.t.Context(), w.company, period)
	require.NoError(w.t, err)
	line := "nothing"
	for _, l := range recap {
		if l.Category == "PPh23" {
			line = fmt.Sprintf("%d of %d, %d", l.TaxAmount, l.TaxableBase, l.Difference)
		}
	}
	return fmt.Sprintf("AP %d cash %d tax %d; %s", w.balance(w.ledger["AP"]), w.balance(w.ledger["CASH"]), w.balance(w.tax), line)
}

// TestTaxWithheldFromASupplier: the supplier gets less, the invoice is settled, and the rest is
// owed to the tax office, in the ledger and in the tax record alike.
func TestTaxWithheldFromASupplier(t *testing.T) {
	w := newWithheld(t)
	c := w.clerk
	bill := w.bill("IDR", "1000000", "110000", 0)
	page := fmt.Sprintf("/finance/ap/invoices/%d", bill)
	choose := func(who *sweepClient, kind int64) string {
		_, body := who.tell(page+"/withholding", url.Values{"withholding_type_id": {fmt.Sprint(kind)}})
		return body
	}
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "Jasa / Services, 2%")
	other, _, _ := w.httpSuite.company("B")
	_, stranger := w.everything("stranger", other)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, page+"/withholding", url.Values{"withholding_type_id": {fmt.Sprint(w.kind)}}, nil).Code)
	w.httpSuite.user("reader", w.company, "finance.ap.view", "finance.ap.payment")
	require.Equal(t, http.StatusForbidden, w.signIn("reader").do(http.MethodPost, page+"/withholding", url.Values{"withholding_type_id": {fmt.Sprint(w.kind)}}, nil).Code)
	body := choose(c, w.kind)
	require.Contains(t, body, "20.000")
	require.Contains(t, body, "1.090.000")
	form := c.do(http.MethodGet, fmt.Sprintf("/finance/ap/payments/new?ap_invoice_id=%d", bill), nil, nil).Body.String()
	require.Contains(t, form, `value="1090000.00"`)

	// Without all that the record needs, and with the tax in it, nothing is paid.
	refused := func(says string, amount any) {
		t.Helper()
		code, body := w.pay(bill, amount)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, body, says)
		require.Contains(t, body, fmt.Sprintf(`value="%v"`, amount), "what was typed is kept")
	}
	refused("tax that has to be withheld", "1110000")
	w.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, w.supplier)
	refused("complete the tax number of the supplier", "1090000")
	w.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, w.supplier)
	w.exec(`UPDATE tax_account_mappings SET effective_from='2099-01-01' WHERE company_id=$1`, w.company)
	refused("the account for this tax", "1090000")
	w.exec(`UPDATE tax_account_mappings SET effective_from='2020-01-01' WHERE company_id=$1`, w.company)
	w.exec(`INSERT INTO tax_periods(company_id,accounting_period_id,status,locked_at) SELECT $1,id,'LOCKED',NOW() FROM accounting_periods WHERE CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id LIMIT 1`, w.company)
	refused("choose another date", "1090000")
	w.exec(`UPDATE tax_periods SET status='OPEN',locked_at=NULL WHERE company_id=$1`, w.company)
	require.Equal(t, "POSTED -", w.state(bill))

	// Half of it, twice.
	code, body := w.pay(bill, "545000")
	require.Equal(t, http.StatusSeeOther, code)
	require.Contains(t, body, "Withheld for tax")
	require.Equal(t, "POSTED 555000.00 10000.00", w.state(bill))
	require.Equal(t, "AP -555000 cash -545000 tax -10000; 10000 of 500000, 0", w.books())
	w.pay(bill, "545000")
	require.Equal(t, "PAID 1110000.00 20000.00", w.state(bill))
	require.Equal(t, "AP 0 cash -1090000 tax -20000; 20000 of 1000000, 0", w.books())

	// One goes back, with what was withheld.
	last := w.id(`SELECT MAX(id) FROM ap_payments`)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ap/payment-reversals/%d", last), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"bounced"}}, nil)
	require.Equal(t, "POSTED 555000.00 10000.00", w.state(bill))
	require.Equal(t, "AP -555000 cash -545000 tax -10000; 10000 of 500000, 0", w.books())

	// Together with an invoice of goods, and with cents. At once, only one of two gets through.
	goods, cents := w.bill("IDR", "1000", "110", 0), w.bill("IDR", "333333.33", "0", w.kind)
	require.Equal(t, "6667 326666.33", w.text(`SELECT due||' '||balance-due FROM ap_invoice_withholding WHERE ap_invoice_id=$1`, cents))
	w.pay(bill, "545000", goods, "1110", cents, "326666.33")
	require.Equal(t, "PAID 1110000.00 20000.00 PAID 1110.00 0.00 PAID 333333.33 6667.00", w.state(bill)+" "+w.state(goods)+" "+w.state(cents))
	require.Equal(t, "AP 0 cash -1417776 tax -26667; 26667 of 1333333, 0", w.books())
	twice := w.bill("IDR", "1000000", "0", w.kind)
	require.Equal(t, 1, w.atOnce("clerk", "/finance/ap/payments", url.Values{"amount": {"980000"}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(twice)}, "allocation_amount": {"980000"}}))
	require.Equal(t, "PAID 1000000.00 20000.00", w.state(twice))
	require.Equal(t, "AP 0 cash -2397776 tax -46667; 46667 of 2333333, 0", w.books())
	require.NotContains(t, choose(c, 0), "Withheld with the payment")
	require.Equal(t, w.kind, w.id(`SELECT withholding_type_id FROM ap_invoices WHERE id=$1`, bill), "a settled invoice keeps its type")
}

// TestTaxWithheldFromAForeignInvoice: in rupiah of the day of the payment; the difference to the
// day of the invoice is one of the exchange rate.
func TestTaxWithheldFromAForeignInvoice(t *testing.T) {
	w := newWithheld(t)
	rate := func(value int) {
		w.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
		w.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,$1,'MANUAL',NOW())`, value)
	}
	rate(10000)
	bill := w.bill("USD", "1000", "0", w.kind)
	rate(11000)
	w.pay(bill, "490")
	require.Equal(t, "POSTED 500.00 10.00", w.state(bill))
	require.Equal(t, "AP -5000000 cash -5390000 tax -110000; 110000 of 5500000, 0", w.books())
	w.pay(bill, "490.01") // a cent too much is rounding, and withheld less
	require.Equal(t, "PAID 1000.00 19.99", w.state(bill))
	require.Equal(t, "AP 0 cash -10780110 tax -219890; 219890 of 11000000, 0", w.books())

}

// batch puts invoices of a supplier into a payment batch, and says what a provider did with them.
type batch struct {
	*withheld
	id, theirs, account int64
	currency            string
}

func (w *withheld) batch(currency string) *batch {
	b := &batch{withheld: w, currency: currency}
	b.account = w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,$2::text,$2::text,$2::text,$3) RETURNING id`, w.company, currency, w.ledger["CASH"])
	b.theirs = w.id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,currency,effective_from,verification_status,hold_payments,created_by,approved_by) VALUES($1,$2,'x','2',$4,'2020-01-01','VERIFIED',FALSE,$3,$3) RETURNING id`, w.company, w.supplier, w.user, currency)
	b.id = w.id(`INSERT INTO treasury_payment_batches(company_id,reference_code,currency,proposed_by,source_bank_account_id) VALUES($1,$5::text||$2||(SELECT COUNT(*) FROM treasury_payment_batches),$5::text,$3,$4) RETURNING id`, w.company, w.suffix, w.user, b.account, currency)
	return b
}

func (b *batch) add(invoice int64, amount string) (int64, error) {
	item, err := treasury.NewPGRepository(b.pool).CreatePaymentBatchItem(b.t.Context(), treasury.PaymentBatchItemCreate{CompanyID: b.company, ActorID: b.user, BatchID: b.id, SupplierID: b.supplier, BankAccountID: b.theirs, Amount: treasury.MustParseAmount(amount), APInvoiceID: &invoice})
	return item.ID, err
}

// settled books what the provider reports: that an amount left on a day.
func (b *batch) settled(item int64, amount string, day time.Time) error {
	result := fmt.Sprintf("r%d-%s", item, b.suffix)
	return pgx.BeginFunc(b.t.Context(), b.pool, func(tx pgx.Tx) error {
		_, err := treasury.NewTreasurySettlementEffects().ApplySettlementEffectsTx(b.t.Context(), tx, payments.SettlementEffectRequest{CompanyID: b.company, EffectKey: result, ActorID: b.user, Result: payments.SettlementResult{
			CompanyID: b.company, ResultID: result, Status: payments.ResultStatusSettled, State: payments.StateSettled, SettledAt: day,
			InstructionReference: automation.ExternalReference{Connection: automation.ConnectionRef{CompanyID: b.company, ConnectionID: 1, Provider: "iris"}, ObjectType: "treasury_payment_item", ObjectID: fmt.Sprintf("treasury-batch-%d-item-%d", b.id, item)},
			SettledAmount:        automation.ExactAmount{Amount: accountingmoney.Must(amount, 2), Currency: b.currency},
		}})
		return err
	})
}

// TestTaxWithheldFromAPaymentBatch: a batch takes what the supplier gets, keeps the invoice as it
// is, and what a provider paid out is booked with its tax.
func TestTaxWithheldFromAPaymentBatch(t *testing.T) {
	w := newWithheld(t)
	w.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	w.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,11000,'MANUAL',NOW())`)
	b := w.batch("USD")
	bill := w.bill("USD", "1000", "0", w.kind)
	page := fmt.Sprintf("/finance/ap/invoices/%d", bill)
	_, err := b.add(bill, "1000")
	require.ErrorIs(t, err, treasury.ErrPaymentInvoiceAllocationLimit, "20 of it are not for the supplier")
	w.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, w.supplier)
	_, err = b.add(bill, "980")
	require.ErrorIs(t, err, tax.ErrWithholdingSetup, "before the money leaves")
	w.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, w.supplier)
	item, err := b.add(bill, "980")
	require.NoError(t, err)

	// Nothing else pays, voids or changes it from now on.
	in := func(who *sweepClient, path string, form url.Values) {
		t.Helper()
		who.quiet()
		_, body := who.tell(path, form)
		require.Contains(t, body, "a payment batch")
	}
	in(w.clerk, page+"/withholding", url.Values{"withholding_type_id": {"0"}})
	in(w.clerk, page+"/void", url.Values{"reason": {"x"}})
	in(w.clerk, "/finance/ap/payments", url.Values{"amount": {"10"}, "ap_invoice_id": {fmt.Sprint(bill)}, "allocation_amount": {"10"}})
	note := w.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,reason,subtotal,total,created_by) VALUES('N'||$1,$2,$3,'USD','x',10,10,$4) RETURNING id`, w.suffix, w.supplier, bill, w.user)
	in(w.clerk, fmt.Sprintf("/finance/ap/debit-notes/%d/post", note), nil)
	require.Equal(t, "POSTED -", w.state(bill))
	require.NoError(t, b.settled(item, "980.00", time.Now()))
	require.Equal(t, "PAID 1000.00 20.00", w.state(bill))
	require.Equal(t, "AP 0 cash -10780000 tax -220000; 220000 of 11000000, 0", w.books())
	require.EqualValues(t, -980, w.id(`SELECT SUM(amount)::bigint FROM bank_transactions WHERE bank_account_id=$1`, b.account))

	// A provider pays a part: the rest of the invoice is free again. While a batch is being paid
	// nobody changes it, and a payment that failed frees its invoice.
	execution := func(item int64, state string) {
		w.exec(`INSERT INTO payment_executions(company_id,connection_id,provider,object_type,object_id,state,payload) SELECT $1,id,'iris','treasury_payment_item',$2,$3,'{}' FROM connector_connections WHERE company_id=$1 LIMIT 1`, w.company, fmt.Sprintf("treasury-batch-%d-item-%d", b.id, item), state)
	}
	w.exec(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'payment','iris','suite','x','healthy')`, w.company)
	part, failed := w.bill("USD", "1000", "0", w.kind), w.bill("USD", "100", "0", 0)
	item, err = b.add(part, "490")
	require.NoError(t, err)
	other, err := b.add(failed, "100")
	require.NoError(t, err)
	w.exec(`UPDATE treasury_payment_batches SET status='PROCESSING' WHERE id=$1`, b.id)
	_, err = b.add(part, "10")
	require.ErrorIs(t, err, treasury.ErrBatchOnItsWay)
	remove := w.clerk.sendAs("application/json", http.MethodDelete, fmt.Sprintf("/finance/treasury/batches/%d/items/%d", b.id, other), "")
	require.Equal(t, http.StatusBadRequest, remove.Code)
	require.Contains(t, remove.Body.String(), "being paid or is finished")
	require.NoError(t, b.settled(item, "490.00", time.Now()))
	w.pay(part, "490")
	require.Equal(t, "PAID 1000.00 20.00", w.state(part))
	in(w.clerk, "/finance/ap/payments", url.Values{"amount": {"100"}, "ap_invoice_id": {fmt.Sprint(failed)}, "allocation_amount": {"100"}})
	execution(other, "FAILED")
	w.pay(failed, "100")
	require.Equal(t, "PAID 100.00 0.00", w.state(failed))
	w.exec(`UPDATE treasury_payment_batches SET status='DRAFT' WHERE id=$1`, b.id)
	w.exec(`UPDATE tax_rule_versions v SET effective_to=CURRENT_DATE-1 FROM tax_withholding_types k WHERE k.id=$1 AND v.id=k.rule_version_id`, w.kind)
	ended := w.bill("USD", "1000", "0", 0)
	w.exec(`UPDATE ap_invoices SET withholding_type_id=$2 WHERE id=$1`, ended, w.kind)
	_, err = b.add(ended, "980")
	require.ErrorIs(t, err, tax.ErrWithholdingRule)
	w.exec(`UPDATE tax_rule_versions v SET effective_to=NULL FROM tax_withholding_types k WHERE k.id=$1 AND v.id=k.rule_version_id`, w.kind)

	// Somebody chooses the type in the moment in which the invoice enters a batch.
	bill = w.bill("USD", "1000", "0", 0)
	busy, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM ap_invoices WHERE id=$1 FOR UPDATE`, bill)
	require.NoError(t, err)
	_, err = busy.Exec(t.Context(), `INSERT INTO treasury_payment_batch_items(batch_id,supplier_id,bank_account_id,amount,ap_invoice_id) VALUES($1,$2,$3,1000,$4)`, b.id, w.supplier, b.theirs, bill)
	require.NoError(t, err)
	chosen := make(chan int)
	go func() {
		chosen <- w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/invoices/%d/withholding", bill), url.Values{"withholding_type_id": {fmt.Sprint(w.kind)}}, nil).Code
	}()
	w.waitForLock()
	require.NoError(t, busy.Commit(t.Context()))
	<-chosen
	require.EqualValues(t, 0, w.id(`SELECT COALESCE(withholding_type_id,0) FROM ap_invoices WHERE id=$1`, bill))
}

// TestNewsAfterTheTaxPeriodIsLocked: money that left is booked in any case. Known news keeps a
// period open, and later news is booked today.
func TestNewsAfterTheTaxPeriodIsLocked(t *testing.T) {
	w := newWithheld(t)
	b := w.batch("IDR")
	bill := w.bill("IDR", "1000000", "0", w.kind)
	item, err := b.add(bill, "980000")
	require.NoError(t, err)
	w.exec(`INSERT INTO accounting_periods(name,start_date,end_date,status) SELECT 'Last '||$1,date_trunc('month',CURRENT_DATE)-INTERVAL '1 month',date_trunc('month',CURRENT_DATE)-INTERVAL '1 day','OPEN' WHERE NOT EXISTS (SELECT 1 FROM accounting_periods WHERE start_date<=CURRENT_DATE-INTERVAL '1 month' AND end_date>=CURRENT_DATE-INTERVAL '1 month')`, w.suffix)
	last := w.id(`INSERT INTO tax_periods(company_id,accounting_period_id) SELECT $1,id FROM accounting_periods WHERE CURRENT_DATE-INTERVAL '1 month' BETWEEN start_date AND end_date ORDER BY id LIMIT 1 RETURNING id`, w.company)
	repository := tax.NewRepository(w.pool)
	w.exec(`INSERT INTO payment_settlement_results(company_id,result_id,connection_id,provider,instruction_type,instruction_id,status,state,fingerprint,payload) VALUES($1,'waits',$2,'iris','x','x','SETTLED','SETTLED','x',JSONB_BUILD_OBJECT('settled_at',CURRENT_DATE-INTERVAL '1 month'))`, w.company,
		w.id(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'payment','iris','suite','x','healthy') RETURNING id`, w.company))
	require.ErrorIs(t, repository.LockPeriod(t.Context(), w.company, last, w.user), tax.ErrUnsettled)
	w.exec(`UPDATE payment_settlement_results SET payload=JSONB_BUILD_OBJECT('settled_at',NOW()) WHERE company_id=$1`, w.company) // of a later month
	require.NoError(t, repository.LockPeriod(t.Context(), w.company, last, w.user))

	left := time.Now().AddDate(0, -1, 0)
	require.NoError(t, b.settled(item, "980000.00", left))
	require.Equal(t, "PAID 1000000.00 20000.00", w.state(bill))
	require.Equal(t, "AP 0 cash -980000 tax -20000; 20000 of 1000000, 0", w.books())
	require.Equal(t, "true true true", w.text(`SELECT (p.paid_at::date=CURRENT_DATE)||' '||(p.note LIKE '%paid '||$2)||' '||(b.date=$2::date) FROM ap_payments p,bank_transactions b WHERE p.supplier_id=$1 AND b.bank_account_id=$3`, w.supplier, left.Format(time.DateOnly), b.account))
}

// TestTwoKindsOfTaxOnOneAccount: payments post them alike, so the ledger is compared with both.
func TestTwoKindsOfTaxOnOneAccount(t *testing.T) {
	w := newWithheld(t)
	rent := w.id(`INSERT INTO tax_withholding_types(rule_version_id,code,article,recognition_event,rate_bps,name) SELECT rule_version_id,'RENT'||code,'PPh4(2)','PAYMENT',1000,'Sewa' FROM tax_withholding_types WHERE id=$1 RETURNING id`, w.kind)
	w.exec(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind,withholding_type_id) SELECT rule_version_id,code,name,article,id FROM tax_withholding_types WHERE id=$1`, rent)
	w.exec(`INSERT INTO tax_account_mappings(company_id,category,account_id,effective_from,created_by) VALUES($1,'PPh4(2)',$2,'2020-01-01',$3)`, w.company, w.tax, w.user)
	services, building := w.bill("IDR", "1000000", "0", w.kind), w.bill("IDR", "1000000", "0", rent)
	w.pay(services, "980000", building, "900000")
	period := w.id(`SELECT MAX(id) FROM tax_periods WHERE company_id=$1`, w.company)
	recap := func() (lines []string) {
		all, err := tax.NewRepository(w.pool).Recap(t.Context(), w.company, period)
		require.NoError(t, err)
		for _, l := range all {
			lines = append(lines, fmt.Sprint(l.Category, " ", l.TaxAmount, " ", l.GLAmount, " ", l.Difference))
		}
		return lines
	}
	require.Equal(t, []string{"PPh23 20000 20000 0", "PPh4(2) 100000 100000 0"}, recap())
	w.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT MAX(id),$2::bigint,0,7 FROM journal_entries WHERE company_id=$1 AND source_module='PROCUREMENT.AP_PAYMENT'`, w.company, w.tax)
	require.Equal(t, []string{"PPh23 20000 20007 -7", "PPh4(2) 100000 100007 -7"}, recap())
}

// TestPaymentsAndReversalsAtOnce: they take the same locks in different places.
func TestPaymentsAndReversalsAtOnce(t *testing.T) {
	w := newWithheld(t)
	const rounds = 6
	var paid, open []int64
	for range 3 * rounds {
		bill := w.bill("IDR", "1000000", "0", w.kind)
		w.pay(bill, "980000")
		paid = append(paid, w.id(`SELECT ap_payment_id FROM ap_payment_allocations WHERE ap_invoice_id=$1`, bill))
		open = append(open, w.bill("IDR", "1000000", "0", w.kind))
	}
	codes := make(chan int, 6*rounds)
	var all sync.WaitGroup
	for worker := range 3 {
		payer, reverser := w.signIn("clerk"), w.signIn("clerk")
		all.Go(func() {
			for i := range rounds {
				codes <- payer.do(http.MethodPost, "/finance/ap/payments", url.Values{"amount": {"980000"}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(open[3*i+worker])}, "allocation_amount": {"980000"}}, nil).Code
			}
		})
		all.Go(func() {
			for i := range rounds {
				codes <- reverser.do(http.MethodPost, fmt.Sprintf("/finance/ap/payment-reversals/%d", paid[3*i+worker]), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}, nil).Code
			}
		})
	}
	all.Wait()
	close(codes)
	for code := range codes {
		require.Equal(t, http.StatusSeeOther, code)
	}
	require.Equal(t, "AP -18000000 cash -17640000 tax -360000; 360000 of 18000000, 0", w.books())
}

// TestTaxIsSetUpOnAPage: from nothing to an invoice with its tax record, without SQL. Rules are
// made by one person and hold once another has reviewed them.
func TestTaxIsSetUpOnAPage(t *testing.T) {
	// Written in 2026. The next rule has not begun yet.
	year := func(from int) string { return fmt.Sprintf("%d-", time.Now().Year()+from) }
	at := strings.NewReplacer("2026-12-31", year(0)+"12-31", "2025-", year(-2), "2026-", year(-1), "2027-", year(1), "2028-", year(2)).Replace
	f := newHTTPSuiteFor(t, "v0.11-finance")
	// Rules are the installation's. Other suites need those that were there, for days of last year, too.
	before := f.text(`SELECT COALESCE(JSONB_AGG(JSONB_BUILD_OBJECT('id',id,'until',effective_to)),'[]')::text FROM tax_rule_versions WHERE reviewed_at IS NOT NULL`)
	t.Cleanup(func() {
		f.exec(`UPDATE tax_rule_versions SET reviewed_at=NULL,reviewed_by=NULL WHERE reviewed_at IS NOT NULL AND id NOT IN (SELECT (b->>'id')::bigint FROM JSONB_ARRAY_ELEMENTS($1::jsonb) b)`, before)
		f.exec(`UPDATE tax_rule_versions r SET effective_to=(b->>'until')::date FROM JSONB_ARRAY_ELEMENTS($1::jsonb) b WHERE r.id=(b->>'id')::bigint AND r.effective_to IS DISTINCT FROM (b->>'until')::date`, before)
	})
	f.exec(`UPDATE tax_rule_versions SET effective_to=effective_from WHERE reviewed_at IS NOT NULL`) // of other tests
	company, customer, _ := f.company("A")
	other, _, _ := f.company("B")
	clerk := f.user("clerk", company)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT a.role_id,p.id FROM rbac_user_role_assignments a,permissions p WHERE a.user_id=$1`, clerk)
	c := f.signIn("clerk")
	reviewer := f.user("reviewer", company, "tax.view", "tax.config.manage", "org.edit")
	f.user("local", company, "tax.view", "tax.config.manage")
	f.user("reader", company, "tax.view")
	ledger := f.controlAccounts()
	const page = "/tax/settings"
	show := func(c *sweepClient) string { return c.do(http.MethodGet, page, nil, nil).Body.String() }
	today := time.Now().Format(time.DateOnly)

	body := show(c)
	for _, missing := range []string{"Identity of the company", "Numbers for output tax invoices", "Account for VAT_OUTPUT", "Account for PPh4(2)", "Reviewed VAT rule"} {
		require.Contains(t, body, missing)
	}
	refused := func(path, says string, form url.Values) {
		t.Helper()
		w := c.do(http.MethodPost, page+path, form, nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), says)
	}
	saved := func(path string, form url.Values) {
		t.Helper()
		w := c.do(http.MethodPost, page+path, form, nil)
		require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	}
	identity := url.Values{"legal_name": {"PT Satu"}, "npwp": {"01.234.567.8-901.234"}, "nitku": {"0123456789012345000000"}, "address": {"Jakarta"}, "identity_from": {at("2026-01-01")}}
	with := func(form url.Values, name, value string) url.Values {
		changed := url.Values{}
		for key, values := range form {
			changed[key] = values
		}
		changed[name] = []string{value}
		return changed
	}
	refused("/identity", "The tax number has 15 or 16 digits", with(identity, "npwp", "12345"))
	refused("/identity", "The NITKU has 22 digits", with(identity, "nitku", "PT"))
	refused("/identity", "cannot be right", with(identity, "identity_from", "0026-01-01"))
	saved("/identity", identity)
	saved("/identity", with(with(identity, "legal_name", "PT Dua"), "identity_from", at("2026-07-01")))
	refused("/identity", "from that day on or later", identity)
	saved("/identity", with(with(identity, "legal_name", "PT Tiga"), "identity_from", at("2026-07-01")))
	require.Equal(t, at("PT Satu 012345678901234 2026-01-01 2026-06-30,PT Tiga 012345678901234 2026-07-01 -"), f.text(`SELECT STRING_AGG(CONCAT_WS(' ',legal_name,npwp,effective_from,COALESCE(effective_to::text,'-')),',' ORDER BY effective_from) FROM company_tax_identities WHERE company_id=$1`, company))

	// A year too far ahead is taken back, and the one before goes on.
	saved("/identity", with(identity, "identity_from", "2062-01-01"))
	refused("/identity", "from that day on or later", with(identity, "identity_from", "2061-01-01"))
	ahead := f.id(`SELECT MAX(id) FROM company_tax_identities WHERE company_id=$1`, company)
	saved(fmt.Sprintf("/identity/%d/remove", ahead), nil)
	require.Equal(t, "PT Tiga", f.text(`SELECT legal_name FROM company_tax_identities WHERE company_id=$1 AND effective_to IS NULL`, company))
	refused(fmt.Sprintf("/identity/%d/remove", f.id(`SELECT MAX(id) FROM company_tax_identities WHERE company_id=$1`, company)), "holds already", nil)

	account := func(category string, id int64) url.Values {
		return url.Values{"category": {category}, "account_id": {fmt.Sprint(id)}, "account_from": {at("2026-01-01")}}
	}
	revenue := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','REVENUE') RETURNING id`, "REV"+f.suffix[8:])
	refused("/accounts", "Choose an active account", account("VAT_OUTPUT", revenue))
	theirs := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'x','LIABILITY',$2) RETURNING id`, "THEIR"+f.suffix[8:], other)
	require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, c.do(http.MethodPost, page+"/accounts", account("VAT_OUTPUT", theirs), nil).Code)
	for category, name := range map[string]string{"VAT_OUTPUT": "TAX", "VAT_INPUT": "VATIN", "PPh23": "GRIR", "PPh4(2)": "GRIR"} {
		saved("/accounts", account(category, ledger[name]))
	}

	refused("/accounts", "The ledger posts this tax to account TAX", account("VAT_OUTPUT", ledger["VATIN"]))
	f.exec(`UPDATE account_mappings SET account_id=$1 WHERE key='ar.invoice.tax'`, ledger["GRIR"])
	require.Contains(t, show(c), "The account for VAT_OUTPUT is not that of the account mapping, GRIR")
	f.exec(`UPDATE account_mappings SET account_id=$1 WHERE key='ar.invoice.tax'`, ledger["TAX"])

	numbers := url.Values{"prefix": {"010." + f.suffix + "."}, "range_start": {"1"}, "range_end": {"99"}, "range_from": {at("2026-01-01")}}
	refused("/ranges", "at least the first one", with(numbers, "range_end", "0"))
	refused("/ranges", "digits only", with(numbers, "range_end", "1.000"))
	saved("/ranges", numbers)
	refused("/ranges", "registered already", with(with(numbers, "range_start", "99"), "range_end", "200"))
	saved("/ranges", with(with(numbers, "range_start", "100"), "range_end", "200"))
	refused("/ranges", "registered already", with(with(numbers, "prefix", "010."+f.suffix+".0"), "range_end", "9"))
	second := f.id(`SELECT MAX(id) FROM tax_invoice_number_ranges WHERE company_id=$1`, company)
	f.exec(`UPDATE tax_invoice_number_ranges SET next_number=103 WHERE id=$1`, second)
	f.exec(`UPDATE tax_invoice_number_ranges SET prefix=prefix||'7.',range_end=2000,digits=4 WHERE id=$1`, second)
	saved(fmt.Sprintf("/ranges/%d/end", second), nil)
	refused("/ranges", "registered already", with(with(with(numbers, "prefix", "010."+f.suffix+".7.0"), "range_start", "101"), "range_end", "101")) // 0101 is one of them
	require.EqualValues(t, 102, f.id(`SELECT range_end FROM tax_invoice_number_ranges WHERE id=$1`, second), "no other number is given out, not even today")
	saved("/ranges", with(with(numbers, "range_start", "500"), "range_end", "600"))
	saved(fmt.Sprintf("/ranges/%d/end", second+1), nil)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM tax_invoice_number_ranges WHERE company_id=$1`, company), "none of the others was used")
	_, stranger := f.everything("stranger", other)
	first := f.id(`SELECT MIN(id) FROM tax_invoice_number_ranges WHERE company_id=$1`, company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, fmt.Sprintf("%s/ranges/%d/end", page, first), nil, nil).Code)
	require.NotContains(t, show(stranger), "PT Tiga")

	// Rules, with a copy of the regulation.
	rule := func(c *sweepClient, form url.Values, source string) (int, string) {
		var sent bytes.Buffer
		parts := multipart.NewWriter(&sent)
		require.NoError(t, parts.WriteField("csrf_token", c.csrf))
		for name, values := range form {
			for _, value := range values {
				require.NoError(t, parts.WriteField(name, value))
			}
		}
		if source != "" {
			file, err := parts.CreateFormFile("source", "pmk.pdf")
			require.NoError(t, err)
			_, _ = file.Write([]byte(source))
		}
		require.NoError(t, parts.Close())
		w := c.sendAs(parts.FormDataContentType(), http.MethodPost, page+"/rules", sent.String())
		return w.Code, w.Body.String()
	}
	vat := url.Values{"kind": {"VAT"}, "version": {"PPN-" + f.suffix}, "rule_from": {at("2026-01-01")}, "source_url": {"https://jdih.example.test/ppn"}, "line_code": {"PPN"}, "line_name": {"PPN"}, "line_percent": {"11"}, "line_article": {""}, "line_object": {""}}
	for says, wrong := range map[string]url.Values{
		"at least one rate":     with(vat, "line_name", ""),
		"between 0 and 100":     with(vat, "line_percent", "11.005"),
		"https:// address":      with(vat, "source_url", "javascript:alert(1)"),
		"Check the days":        with(vat, "rule_until", at("2025-01-01")),
		"code for the version":  with(vat, "version", " "),
		"Line 1: choose the ar": with(vat, "kind", "WITHHOLDING"),
	} {
		if says == "at least one rate" {
			wrong["line_code"], wrong["line_percent"] = []string{""}, []string{""}
		}
		code, body := rule(c, wrong, "text")
		require.Equal(t, http.StatusBadRequest, code, says)
		require.Contains(t, body, says)
	}
	code, body := rule(c, vat, "")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "copy of the regulation")
	require.Contains(t, body, `value="PPN-`+f.suffix, "what was typed is kept")
	code, body = rule(c, vat, "text")
	require.Equal(t, http.StatusSeeOther, code, body)
	id := f.id(`SELECT MAX(id) FROM tax_rule_versions`)
	require.Equal(t, "sha256:982d9e3eb996f559e633f4d194def3761d909f5a3b647d1a851fead67c32c9d1", f.text(`SELECT source_checksum FROM tax_rule_versions WHERE id=$1`, id))
	review := fmt.Sprintf("/rules/%d/review", id)
	refused(review, "Somebody else has to review", nil)
	require.Contains(t, show(c), "Reviewed VAT rule")
	require.Equal(t, http.StatusForbidden, f.signIn("reader").do(http.MethodPost, page+review, nil, nil).Code)
	require.NotContains(t, show(f.signIn("reader")), `method="post" action="/tax/settings`)
	local := f.signIn("local")
	w := local.do(http.MethodPost, page+review, nil, nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "only an organization administrator")
	require.Equal(t, http.StatusSeeOther, f.signIn("reviewer").do(http.MethodPost, page+review, nil, nil).Code)
	require.Equal(t, reviewer, f.id(`SELECT reviewed_by FROM tax_rule_versions WHERE id=$1`, id))
	refused(fmt.Sprintf("/rules/%d/delete", id), "has been reviewed already", nil)
	require.Contains(t, show(c), "Everything that VAT needs is there")

	// The next one ends it, and one in between is refused.
	next := with(with(vat, "version", "PPN2-"+f.suffix), "rule_from", at("2027-01-01"))
	rule(c, with(next, "line_percent", "12"), "text")
	between := with(with(vat, "version", "PPN3-"+f.suffix), "rule_from", at("2026-06-01"))
	rule(c, between, "text")
	id = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, "PPN2-"+f.suffix)
	reviews := f.signIn("reviewer")
	require.Equal(t, http.StatusSeeOther, reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, id), nil, nil).Code)
	require.Equal(t, at("2026-12-31"), f.text(`SELECT effective_to::text FROM tax_rule_versions WHERE version_code=$1`, "PPN-"+f.suffix))
	saved(fmt.Sprintf("/rules/%d/delete", id), nil)
	require.Equal(t, "-", f.text(`SELECT COALESCE(effective_to::text,'-') FROM tax_rule_versions WHERE version_code=$1`, "PPN-"+f.suffix), "the next one had not begun, and is gone")
	f.exec(at(`UPDATE tax_rule_versions SET effective_to='2027-06-30' WHERE version_code=$1`), "PPN-"+f.suffix)
	rule(c, next, "text")
	id = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, "PPN2-"+f.suffix)
	reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, id), nil, nil)
	saved(fmt.Sprintf("/rules/%d/delete", id), nil)
	require.Equal(t, at("2027-06-30"), f.text(`SELECT effective_to::text FROM tax_rule_versions WHERE version_code=$1`, "PPN-"+f.suffix), "the end that somebody had entered for it")
	// Two of the next, taken back in both orders: the first goes on until what is still there, and in the end as
	// long as it was meant to.
	endOfFirst := func() string {
		return f.text(`SELECT COALESCE(effective_to::text,'-') FROM tax_rule_versions WHERE version_code=$1`, "PPN-"+f.suffix)
	}
	for _, end := range []string{"-", at("2028-12-31")} {
		for _, order := range [][]string{{"LATE", "EARLY"}, {"EARLY", "LATE"}} {
			f.exec(`UPDATE tax_rule_versions SET effective_to=NULLIF($2,'-')::date WHERE version_code=$1`, "PPN-"+f.suffix, end)
			ids := map[string]int64{}
			for name, days := range map[string][2]string{"LATE": {at("2027-07-01"), ""}, "EARLY": {at("2027-04-01"), at("2027-06-30")}} {
				rule(c, with(with(with(next, "version", name+"-"+f.suffix), "rule_from", days[0]), "rule_until", days[1]), "text")
				ids[name] = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, name+"-"+f.suffix)
			}
			for _, name := range []string{"LATE", "EARLY"} {
				require.Equal(t, http.StatusSeeOther, reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, ids[name]), nil, nil).Code)
			}
			require.Equal(t, at("2027-03-31"), endOfFirst())
			saved(fmt.Sprintf("/rules/%d/delete", ids[order[0]]), nil)
			require.Equal(t, map[string]string{"LATE": at("2027-03-31"), "EARLY": at("2027-06-30")}[order[0]], endOfFirst())
			saved(fmt.Sprintf("/rules/%d/delete", ids[order[1]]), nil)
			require.Equal(t, end, endOfFirst(), "%v", order)
		}
	}
	f.exec(`UPDATE tax_rule_versions SET effective_to=NULL WHERE version_code=$1`, "PPN-"+f.suffix)
	rule(c, next, "text")
	id = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, "PPN2-"+f.suffix)
	reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, id), nil, nil)
	id = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, "PPN3-"+f.suffix)
	require.Contains(t, reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, id), nil, nil).Body.String(), "from that day on or later")
	saved(fmt.Sprintf("/rules/%d/delete", id), nil)

	// It works: an invoice gets its tax record and its number, and a type can be withheld.
	f.exec(`UPDATE customers SET tax_id='0123456789012345' WHERE id=$1`, customer)
	c.do(http.MethodPost, "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {"S" + f.suffix}, "subtotal": {"1000"}, "tax_amount": {"110"}, "total": {"1110"}, "due_date": {today}, "currency": {"IDR"}}, nil)
	invoice := f.id(`SELECT id FROM ar_invoices WHERE number=$1`, "S"+f.suffix)
	c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", invoice), nil, nil)
	require.Equal(t, "010."+f.suffix+".01", f.text(`SELECT faktur_number FROM ar_invoices WHERE id=$1`, invoice))
	withhold := url.Values{"kind": {"WITHHOLDING"}, "version": {"PPH-" + f.suffix}, "rule_from": {at("2026-01-01")}, "source_url": {"https://jdih.example.test/pph"}, "line_code": {"JASA", "SEWA"}, "line_name": {"Jasa " + f.suffix, "Sewa " + f.suffix}, "line_percent": {"2", "10"}, "line_article": {"PPh23", "PPh4(2)"}, "line_object": {"24-104-01", ""},
		"line_percent_without": {"4", ""}, "line_event": {"INVOICE", "PAYMENT"}}
	code, body = rule(c, with(withhold, "line_percent_without", "1.5"), "text")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "the rate without a tax number is not lower than the rate")
	require.Contains(t, body, `value="1.5"`, "what was typed is kept")
	code, body = rule(c, withhold, "text")
	require.Equal(t, http.StatusSeeOther, code, body)
	id = f.id(`SELECT id FROM tax_rule_versions WHERE version_code=$1`, "PPH-"+f.suffix)
	require.Equal(t, http.StatusSeeOther, reviews.do(http.MethodPost, fmt.Sprintf("%s/rules/%d/review", page, id), nil, nil).Code)
	types, err := f.pool.Query(t.Context(), `SELECT CONCAT_WS(' ',w.code,w.rate_bps,w.no_tax_id_rate_bps,w.recognition_event,c.tax_kind) FROM tax_withholding_types w JOIN tax_codes c ON c.withholding_type_id=w.id WHERE w.rule_version_id=$1 ORDER BY 1`, id)
	require.NoError(t, err)
	lines, err := pgx.CollectRows(types, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"JASA 200 400 INVOICE PPh23", "SEWA 1000 PAYMENT PPh4(2)"}, lines)
	require.Contains(t, show(c), "Without a tax number <span>4%</span>")
	require.Contains(t, show(c), "Withheld with the invoice</div>")
	withhold = url.Values{"kind": {"WITHHOLDING"}, "version": {"PPH2-" + f.suffix}, "rule_from": {at("2027-01-01")}, "source_url": {"https://jdih.example.test/pph"}, "line_code": {"SEWA"}, "line_name": {"Sewa"}, "line_percent": {"10"}, "line_article": {"PPh4(2)"}, "line_object": {""}}
	code, body = rule(c, withhold, "text")
	require.Equal(t, http.StatusSeeOther, code, body)
	require.Contains(t, show(reviews), "<strong>Mengakhiri / Ends</strong> <span>JASA</span>")
}

// TestABatchPaidAtTheBankIsBooked: confirming an exported batch records a payment for each
// supplier, from the account of the bank, with its tax, and once.
func TestABatchPaidAtTheBankIsBooked(t *testing.T) {
	w := newWithheld(t)
	b := w.batch("IDR")
	bank := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "BANK"+w.suffix[8:])
	w.exec(`UPDATE bank_accounts SET gl_account_id=$2 WHERE id=$1`, b.account, bank)
	services, goods := w.bill("IDR", "1000000", "110000", w.kind), w.bill("IDR", "500000", "0", 0)
	_, err := b.add(services, "1090000")
	require.NoError(t, err)
	_, err = b.add(goods, "300000")
	require.NoError(t, err)
	settle := func(who *sweepClient, day string) (int, string) {
		answer := who.sendAs("application/json", http.MethodPost, fmt.Sprintf("/finance/treasury/batches/%d/settle", b.id), fmt.Sprintf(`{"paid_at":%q}`, day))
		return answer.Code, answer.Body.String()
	}
	now := time.Now()
	today := now.Format(time.DateOnly)
	code, body := settle(w.clerk, today)
	require.Equal(t, http.StatusBadRequest, code, "it was not exported")
	w.exec(`UPDATE treasury_payment_batches SET status='EXPORTED',exported_at=NOW() WHERE id=$1`, b.id)
	for _, day := range []string{now.AddDate(0, 0, 1).Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)} {
		code, body = settle(w.clerk, day)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, body, "between the day it was exported and today")
	}
	other, _, _ := w.httpSuite.company("B")
	_, stranger := w.everything("stranger", other)
	code, _ = settle(stranger, today)
	require.NotEqual(t, http.StatusOK, code)
	require.Equal(t, "POSTED - POSTED -", w.state(services)+" "+w.state(goods))

	// The tax cannot be recorded at first: nothing is confirmed until it can.
	w.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, w.supplier)
	code, body = settle(w.clerk, today)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "tax number of the supplier")
	require.Equal(t, "EXPORTED", w.text(`SELECT status FROM treasury_payment_batches WHERE id=$1`, b.id))
	w.exec(`UPDATE suppliers SET tax_id='0123456789012345' WHERE id=$1`, w.supplier)
	for range 2 {
		code, body = settle(w.clerk, "")
		require.Equal(t, http.StatusOK, code, body)
	}
	require.Equal(t, "PAID 1110000.00 20000.00 POSTED 300000.00 0.00", w.state(services)+" "+w.state(goods))
	require.Equal(t, "AP -200000 cash 0 tax -20000; 20000 of 1000000, 0", w.books())
	require.EqualValues(t, -1390000, w.balance(bank), "from the account of the bank")
	require.Equal(t, "SETTLED 1", w.text(`SELECT b.status||' '||(SELECT COUNT(*) FROM ap_payments WHERE supplier_id=$2) FROM treasury_payment_batches b WHERE b.id=$1`, b.id, w.supplier))
	w.pay(goods, "200000")
	require.Equal(t, "PAID 500000.00 0.00", w.state(goods), "the rest is no longer in a batch")
	payment := w.id(`SELECT id FROM ap_payments WHERE number LIKE 'PAY-BATCH-%' AND supplier_id=$1`, w.supplier)
	require.Equal(t, http.StatusSeeOther, w.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/payment-reversals/%d", payment), url.Values{"day": {today}, "reason": {"returned"}}, nil).Code)
	require.EqualValues(t, 0, w.balance(bank), "and back")
}

// TestABatchOnItsWayStaysAsItIs: whoever changes a batch while it goes out waits, and is refused;
// what is in it cannot be paid a second time.
func TestABatchOnItsWayStaysAsItIs(t *testing.T) {
	w := newWithheld(t)
	b := w.batch("IDR")
	first, second := w.bill("IDR", "1000", "0", 0), w.bill("IDR", "500", "0", 0)
	item, err := b.add(first, "1000")
	require.NoError(t, err)
	path := fmt.Sprintf("/finance/treasury/batches/%d", b.id)
	call := func(who *sweepClient, method, path, body string) (int, string) {
		answer := who.sendAs("application/json", method, path, body)
		return answer.Code, answer.Body.String()
	}
	status := func() string { return w.text(`SELECT status FROM treasury_payment_batches WHERE id=$1`, b.id) }

	// goesOut sets a status in a transaction that commits once the change waits for it.
	goesOut := func(status string, change func()) {
		w.exec(`UPDATE treasury_payment_batches SET status='APPROVED' WHERE id=$1`, b.id)
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(t.Context()) }()
		_, err = tx.Exec(t.Context(), `UPDATE treasury_payment_batches SET status=$2,exported_at=NOW() WHERE id=$1`, b.id, status)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() { defer close(done); change() }()
		w.waitForLock()
		require.NoError(t, tx.Commit(t.Context()))
		<-done
	}
	goesOut("EXPORTED", func() {
		code, body := call(w.clerk, http.MethodDelete, fmt.Sprintf("%s/items/%d", path, item), "")
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Contains(t, body, "being paid or is finished")
	})
	goesOut("PROCESSING", func() {
		_, err := b.add(second, "500")
		assert.ErrorIs(t, err, treasury.ErrBatchOnItsWay)
	})
	require.Equal(t, "PROCESSING 1", w.text(`SELECT b.status||' '||(SELECT COUNT(*) FROM treasury_payment_batch_items WHERE batch_id=b.id AND status='ACTIVE') FROM treasury_payment_batches b WHERE id=$1`, b.id))

	// A batch is only given back when nothing of it went to a provider.
	repository := treasury.NewPGRepository(w.pool)
	w.exec(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'payment','iris','suite','x','healthy')`, w.company)
	w.exec(`INSERT INTO payment_executions(company_id,connection_id,provider,object_type,object_id,state,payload) SELECT $1,id,'iris','treasury_payment_item',$2,'SUBMITTED','{}' FROM connector_connections WHERE company_id=$1`, w.company, fmt.Sprintf("treasury-batch-%d-item-%d", b.id, item))
	require.NoError(t, repository.ReleasePaymentBatch(t.Context(), w.company, b.id))
	require.Equal(t, "PROCESSING", status())
	w.exec(`DELETE FROM payment_executions WHERE company_id=$1`, w.company)
	require.NoError(t, repository.ReleasePaymentBatch(t.Context(), w.company, b.id))
	require.Equal(t, "APPROVED", status())
	require.Error(t, repository.RemovePaymentBatchItem(t.Context(), w.company+1, b.id, item, w.user), "it is not a batch of that company")
	require.Equal(t, "APPROVED 1", w.text(`SELECT b.status||' '||(SELECT COUNT(*) FROM treasury_payment_batch_items WHERE batch_id=b.id AND status='ACTIVE') FROM treasury_payment_batches b WHERE id=$1`, b.id))

	// Who approves a batch approves what they read.
	_, err = repository.UpdatePaymentBatchStatus(t.Context(), treasury.PaymentBatchStatusUpdate{CompanyID: w.company, ID: b.id, Was: "APPROVED", Revision: 99, Status: "PROCESSING"})
	require.ErrorIs(t, err, treasury.ErrPaymentBatchRevisionConflict)

	// The bank refuses the file: the batch ends, with a reason, and its invoice can be paid by hand.
	code, _ := call(w.clerk, http.MethodPost, path+"/cancel", `{"reason":"early"}`)
	require.Equal(t, http.StatusBadRequest, code, "the bank does not have it")
	w.exec(`UPDATE treasury_payment_batches SET status='EXPORTED',exported_at=NOW() WHERE id=$1`, b.id)
	code, body := call(w.clerk, http.MethodPost, path+"/cancel", `{"reason":" "}`)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "Say why")
	other, _, _ := w.httpSuite.company("B")
	_, stranger := w.everything("stranger", other)
	code, _ = call(stranger, http.MethodPost, path+"/cancel", `{"reason":"mine"}`)
	require.NotEqual(t, http.StatusOK, code)
	require.Equal(t, "EXPORTED", status())
	code, body = call(w.clerk, http.MethodPost, path+"/cancel", `{"reason":"file refused"}`)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "CANCELLED file refused", status()+" "+w.text(`SELECT meta->>'reason' FROM audit_logs WHERE entity='treasury_payment_batch' AND action='cancel' AND entity_id=$1 AND company_id=$2`, fmt.Sprint(b.id), w.company))
	code, _ = call(w.clerk, http.MethodPost, path+"/settle", `{}`)
	require.Equal(t, http.StatusBadRequest, code)
	w.pay(first, "1000")
	require.Equal(t, "PAID 1000.00 0.00", w.state(first))

	// Two people confirm one batch: both hear that it is confirmed, and it is booked once.
	b = w.batch("IDR")
	path = fmt.Sprintf("/finance/treasury/batches/%d", b.id)
	_, err = b.add(second, "200")
	require.NoError(t, err)
	w.exec(`UPDATE treasury_payment_batches SET status='EXPORTED',exported_at=NOW() WHERE id=$1`, b.id)
	var people sync.WaitGroup
	for range 4 {
		people.Go(func() {
			code, body := call(w.clerk, http.MethodPost, path+"/settle", `{}`)
			assert.Equal(t, http.StatusOK, code, body)
		})
	}
	people.Wait()
	require.Equal(t, "SETTLED", status())
	require.Equal(t, "POSTED 200.00 0.00", w.state(second))
}
