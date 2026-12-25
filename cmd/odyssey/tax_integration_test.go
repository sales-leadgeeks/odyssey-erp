//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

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
	require.NoError(t, service.RecordARInvoice(t.Context(), old, user))
	c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/void", old), url.Values{"reason": {"x"}}, nil)
	require.Equal(t, "AR_INVOICE true,AR_INVOICE_CANCEL false", f.text(`SELECT STRING_AGG(l.source_type||' '||(p.end_date<CURRENT_DATE),',' ORDER BY l.id) FROM tax_ledger_entries l JOIN tax_documents d ON d.id=l.tax_document_id JOIN tax_periods t ON t.id=l.tax_period_id JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE d.source_type='AR_INVOICE' AND d.source_id=$1`, old))

	// A period is locked once it is over, both agree, and every document has a tax record; that
	// cannot be undone.
	require.Contains(t, c.do(http.MethodGet, "/tax", nil, nil).Body.String(), "Other movements")
	lock := func(period int64) string {
		for range 30 { // earlier messages
			c.do(http.MethodGet, "/tax", nil, nil)
		}
		_, page := c.tell(fmt.Sprintf("/tax/periods/%d/lock", period), nil)
		return page
	}
	last := f.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date<CURRENT_DATE`, company)
	require.Contains(t, lock(last), "does not agree", "the old invoice has no journal")
	f.exec(`WITH j AS (INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT period_id,CURRENT_DATE-INTERVAL '1 month','AR.INVOICE','x',company_id FROM journal_entries WHERE company_id=$1 LIMIT 1 RETURNING id)
		INSERT INTO journal_lines(je_id,account_id,debit,credit) SELECT id,$2::bigint,0,110 FROM j UNION ALL SELECT id,$3::bigint,110,0 FROM j`, company, ledger["TAX"], ledger["AR"])
	abroad := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('EXPORT'||$1,$2,'IDR',5000,5000,'POSTED',NOW(),NOW()-INTERVAL '1 month') RETURNING id`, f.suffix, customer)
	require.Contains(t, lock(last), "has documents without a tax record")
	require.NoError(t, service.RecordARInvoice(t.Context(), abroad, user))
	till := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT period_id,CURRENT_DATE-INTERVAL '1 month','POS.SALE','x',company_id FROM journal_entries WHERE company_id=$1 LIMIT 1 RETURNING id`, company)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,0,11),($1,$3,11,0)`, till, ledger["TAX"], ledger["CASH"])
	require.Contains(t, lock(last), "does not agree", "sales at the till have no tax document yet")
	f.exec(`DELETE FROM journal_entries WHERE id=$1`, till)
	require.Contains(t, lock(last), "Tax period locked")
	current := f.id(`SELECT t.id FROM tax_periods t JOIN accounting_periods p ON p.id=t.accounting_period_id WHERE t.company_id=$1 AND p.end_date>=CURRENT_DATE`, company)
	require.ErrorIs(t, tax.NewRepository(f.pool).LockPeriod(t.Context(), company, current, user), tax.ErrPeriodNotOver)

	// What is cancelled cannot be replaced, or the tax would go back twice.
	cancelled := f.id(`SELECT id FROM tax_documents WHERE source_type='AR_INVOICE' AND source_id=$1`, old)
	require.ErrorIs(t, service.Replace(t.Context(), cancelled, cancelled-1, user, "x"), tax.ErrNotIssued)
	require.ErrorIs(t, service.Cancel(t.Context(), cancelled, user, "x"), tax.ErrNotIssued)
}
