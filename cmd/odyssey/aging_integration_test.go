//go:build integration

package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/revaluation"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
)

// TestWhatIsOwedOnADay: receivables and payables of two companies, with payments and notes
// before and after the day, a foreign currency, and documents that do not count.
func TestWhatIsOwedOnADay(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, _ := f.company("A")
	other, stranger, _ := f.company("B")
	user := f.user("accountant", company, "finance.ar.view", "finance.ap.view", "finance.view_analytics")
	supplier := f.id(`INSERT INTO suppliers(code,name) VALUES($1,$1) RETURNING id`, "AG"+f.suffix) // of every company
	warehouse := f.warehouse(company, "AG")
	branch := f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, warehouse)
	receipt := f.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status) VALUES($1,$2,$3,'POSTED') RETURNING id`, "AG"+f.suffix, supplier, warehouse)

	day := time.Date(2014, 6, 30, 0, 0, 0, 0, time.UTC)
	at := func(days int) string { return day.AddDate(0, 0, days).Format(time.DateOnly) }
	number := 0
	next := func(kind string) string { number++; return fmt.Sprint(kind, number, f.suffix) }
	type document struct {
		status        string
		posted, due   int // days from the day
		total, rate   string
		paid          map[int]string // by day
		noted, voided int            // 10 is noted on that day; zero for none
		foreign       bool
		inBranch      bool
	}
	receivable := func(d document) {
		owner := customer
		if d.foreign {
			owner = stranger
		}
		var voided any
		if d.voided != 0 {
			voided = at(d.voided)
		}
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,posted_at,created_at,fx_rate,voided_at) VALUES($1,$2,$3::numeric,$4,$5::date,$6::date,$6::date,NULLIF($7,'')::numeric,$8::date) RETURNING id`, next("I"), owner, d.total, d.status, at(d.due), at(d.posted), d.rate, voided)
		for paid, amount := range d.paid {
			payment := f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at) VALUES($1,$2,$3::numeric,$4::date) RETURNING id`, next("P"), id, amount, at(paid))
			f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,$3::numeric)`, payment, id, amount)
		}
		if d.noted != 0 {
			note := f.id(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,total,status,posted_at,created_by) VALUES($1,$2,$3,10,'POSTED',$4::date,$5) RETURNING id`, next("N"), owner, id, at(d.noted), user)
			f.exec(`INSERT INTO ar_credit_note_allocations(ar_credit_note_id,ar_invoice_id,amount) VALUES($1,$2,10)`, note, id)
		}
	}
	payable := func(d document) {
		owner := company
		if d.foreign {
			owner = other
		}
		var voided, grn any
		if d.voided != 0 {
			voided = at(d.voided)
		}
		if d.inBranch {
			grn = receipt
		}
		id := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,total,status,due_at,posted_at,issued_at,fx_rate,voided_at,grn_id) VALUES($1,$2,$3,$4::numeric,$5,$6::date,$7::date,$7::date,NULLIF($8,'')::numeric,$9::date,$10) RETURNING id`, next("B"), supplier, owner, d.total, d.status, at(d.due), at(d.posted), d.rate, voided, grn)
		for paid, amount := range d.paid {
			payment := f.id(`INSERT INTO ap_payments(number,supplier_id,amount,paid_at,company_id) VALUES($1,$2,$3::numeric,$4::date,(SELECT company_id FROM ap_invoices WHERE id=$5)) RETURNING id`, next("Q"), supplier, amount, at(paid), id)
			f.exec(`INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) VALUES($1,$2,$3::numeric)`, payment, id, amount)
		}
		if d.noted != 0 {
			note := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,total,status,posted_at,created_by) VALUES($1,$2,$3,10,'POSTED',$4::date,$5) RETURNING id`, next("D"), supplier, id, at(d.noted), user)
			f.exec(`INSERT INTO ap_debit_note_allocations(ap_debit_note_id,ap_invoice_id,amount) VALUES($1,$2,10)`, note, id)
		}
	}
	for _, d := range []document{
		{status: "POSTED", posted: -5, due: 0, total: "100"},                                             // due today
		{status: "POSTED", posted: -5, due: -1, total: "200", paid: map[int]string{-1: "50", 1: "30"}},   // 150
		{status: "POSTED", posted: -60, due: -30, total: "1000"},                                         // 30 days
		{status: "POSTED", posted: -60, due: -31, total: "300", noted: -2},                               // 290
		{status: "PAID", posted: -99, due: -90, total: "400", paid: map[int]string{-3: "100", 5: "300"}}, // 300 on the day
		{status: "PAID", posted: -99, due: -90, total: "5000"},                                           // an old payment without an allocation
		{status: "PAID", posted: -99, due: -90, total: "600", paid: map[int]string{-3: "600"}},           // settled
		{status: "POSTED", posted: -200, due: -91, total: "10", rate: "15000.5"},                         // foreign currency
		{status: "VOID", posted: -9, due: 3, total: "7", voided: 2},                                      // voided afterwards
		{status: "VOID", posted: -9, due: 3, total: "70000", voided: -2},                                 // voided before
		{status: "POSTED", posted: 1, due: 30, total: "80000"},                                           // posted afterwards
		{status: "DRAFT", posted: -9, due: 3, total: "90000"},                                            //
		{status: "POSTED", posted: -5, due: -1, total: "999", foreign: true},                             // of the other company
	} {
		receivable(d)
		d.inBranch = d.rate != ""
		payable(d)
	}
	want := aging.Buckets{NotDue: 107, Days30: 1150, Days60: 290, Days90: 300, Older: 150005}
	got, err := aging.Receivables(t.Context(), f.pool, company, nil, day)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = aging.Payables(t.Context(), f.pool, company, nil, day)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = aging.Payables(t.Context(), f.pool, company, &branch, day)
	require.NoError(t, err)
	require.Equal(t, aging.Buckets{Older: 150005}, got)

	// In a foreign currency the same is open for the revaluation.
	f.exec(`UPDATE ar_invoices SET currency='USD' WHERE number LIKE '%'||$1`, f.suffix)
	f.exec(`UPDATE ap_invoices SET currency='USD' WHERE number LIKE '%'||$1`, f.suffix)
	balances, err := revaluation.Open(t.Context(), f.pool, company, day)
	require.NoError(t, err)
	open := map[revaluation.Kind]float64{}
	for _, b := range balances {
		table := "ar_invoices"
		if b.Kind == revaluation.APInvoice {
			table = "ap_invoices"
		}
		if f.id(`SELECT COUNT(*) FROM `+table+` WHERE id=$1 AND number LIKE '%'||$2 AND total<>999`, b.DocumentID, f.suffix) == 1 {
			open[b.Kind] += b.Carried.Float64()
		}
	}
	require.Equal(t, map[revaluation.Kind]float64{"AR_INVOICE": 151852, "AP_INVOICE": 151852}, open)
	f.exec(`UPDATE ar_invoices SET currency='IDR' WHERE number LIKE '%'||$1`, f.suffix)
	f.exec(`UPDATE ap_invoices SET currency='IDR' WHERE number LIKE '%'||$1`, f.suffix)

	c := f.signIn("accountant")
	for _, side := range []string{"ar", "ap"} {
		body := c.do(http.MethodGet, "/finance/"+side+"/aging?as_of="+at(0), nil, nil).Body.String()
		for _, text := range []string{"107,00", "1.150,00", "290,00", "300,00", "150.005,00", "151.852,00", `value="2014-06-30"`} {
			require.Contains(t, body, text, side)
		}
		w := c.do(http.MethodGet, "/finance/"+side+"/aging?as_of=yesterday", nil, nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "Write the date as 2026-12-31")
	}
	body := c.do(http.MethodGet, "/analytics?period=2014-06", nil, nil).Body.String()
	require.Contains(t, body, "150.005,00")
	require.Contains(t, body, `action="/analytics"`, "the filter led to a page that does not exist")
}

// TestAnalyticsReadTheLedger: the dashboards showed the day on which their views were made.
func TestAnalyticsReadTheLedger(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	_, period := f.period(company, 2015, 3)
	account := func(code, kind string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite',$2::account_type) RETURNING id`, code+f.suffix[8:], kind)
	}
	cash, bank, sales, goods, rent := account("11A", "ASSET"), account("11B", "ASSET"), account("4", "REVENUE"), account("5", "EXPENSE"), account("6", "EXPENSE")
	post := func(company any, debit, credit int64, amount int) {
		entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) VALUES($1,'2015-03-05','SUITE',$2::uuid,'x',$3) RETURNING id`, period, uuid.NewString(), company)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$4,0,$5),($1,$3,0,$4,$5)`, entry, debit, credit, amount, company)
	}
	figures := func(company int64) string {
		return f.text(`SELECT COALESCE((SELECT CONCAT_WS(' ',revenue::int,cogs::int,opex::int,net::int) FROM monthly_results WHERE company_id=$1 AND period='2015-03'),'-')||' | '||COALESCE((SELECT CONCAT_WS(' ',cash_in::int,cash_out::int) FROM monthly_cash_flow WHERE company_id=$1 AND period='2015-03'),'-')`, company)
	}
	require.Equal(t, "- | -", figures(company))
	post(company, cash, sales, 100)
	post(company, goods, cash, 30)
	post(company, rent, cash, 20)
	post(company, bank, cash, 15) // from one pocket to the other
	require.Equal(t, "100 30 20 50 | 100 50", figures(company))
	post(other, cash, sales, 7)
	post(nil, cash, sales, 9000) // an elimination, or nobody knows whose
	require.Equal(t, "100 30 20 50 | 100 50", figures(company))
	require.Equal(t, "7 0 0 7 | 7 0", figures(other))
}

// TestAStatementOfACustomer lists what happened, by currency, with the balance after each.
func TestAStatementOfACustomer(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, customer, _ := f.company("A")
	_, stranger, _ := f.company("B")
	f.exec(`UPDATE customers SET name='PT Pelanggan' WHERE id=$1`, customer)
	user := f.user("accountant", company, "finance.ar.view")
	invoice := func(name, day, status, currency string, total int) int64 {
		return f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,posted_at,currency) VALUES($1,$2,$3,$4,$5::date+30,$5::date,$6) RETURNING id`, name+f.suffix, customer, total, status, day, currency)
	}
	first := invoice("OLD", "2014-01-10", "PAID", "IDR", 500)
	second := invoice("NEW", "2014-03-05", "POSTED", "IDR", 1000)
	dollars := invoice("USD", "2014-03-06", "POSTED", "USD", 7)
	invoice("VOID", "2014-03-07", "VOID", "IDR", 90000)
	f.exec(`UPDATE ar_invoices SET voided_at='2014-04-02' WHERE number=$1`, "VOID"+f.suffix)
	never := invoice("NEVER", "2014-03-07", "VOID", "IDR", 90000)
	f.exec(`UPDATE ar_invoices SET posted_at=NULL,voided_at='2014-03-08' WHERE id=$1`, never)
	invoice("DRAFT", "2014-03-07", "DRAFT", "IDR", 90000)
	invoice("LATER", "2014-04-01", "POSTED", "IDR", 90000)
	pay := func(name string, invoice int64, day string, amount int) {
		f.exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at) VALUES($1,$2,$3,$4::date)`, name+f.suffix, invoice, amount, day)
	}
	pay("P1", first, "2014-02-10", 200)
	pay("P2", first, "2014-03-05", 300)
	pay("P3", dollars, "2014-03-31", 7)
	f.exec(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,total,status,posted_at,created_by) VALUES($1,$2,$3,100,'POSTED','2014-03-20',$4),($5,$2,$3,90000,'DRAFT',NULL,$4)`, "CN"+f.suffix, customer, second, user, "CD"+f.suffix)

	c := f.signIn("accountant")
	page := func(customer int64, days string) (int, string) {
		w := c.do(http.MethodGet, fmt.Sprintf("/finance/ar/customer-statement?customer=%d&%s", customer, days), nil, nil)
		text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(strings.ReplaceAll(w.Body.String(), f.suffix, ""), " ")
		return w.Code, strings.Join(strings.Fields(text), " ")
	}
	code, text := page(customer, "from=2014-03-01&to=2014-03-31")
	require.Equal(t, http.StatusOK, code)
	for _, want := range []string{
		"Saldo awal / Opening balance 300,00 2014-03-05 Faktur / Invoice NEW 1.000,00 1.300,00 2014-03-05 Pembayaran / Payment P2 -300,00 1.000,00 2014-03-07 Faktur / Invoice VOID 90.000,00 91.000,00 2014-03-20 Nota kredit / Credit note CN -100,00 90.900,00 2014-03-31 Saldo akhir / Closing balance 90.900,00",
		"Saldo awal / Opening balance 0,00 2014-03-06 Faktur / Invoice USD 7,00 7,00 2014-03-31 Pembayaran / Payment P3 -7,00 0,00 2014-03-31 Saldo akhir / Closing balance 0,00",
	} {
		require.Contains(t, text, want)
	}
	require.NotContains(t, text, "DRAFT")
	require.NotContains(t, text, "NEVER")
	_, text = page(customer, "from=2014-04-01&to=2014-04-30")
	require.Contains(t, text, "Faktur / Invoice LATER 90.000,00 180.900,00 2014-04-02 Faktur dibatalkan / Invoice voided VOID -90.000,00 90.900,00 2014-04-30", "on the day on which it was voided, as in ageing")
	_, text = page(customer, "from=2014-05-01&to=2014-05-31")
	require.Contains(t, text, "Opening balance 90.900,00 2014-05-31 Saldo akhir / Closing balance 90.900,00", "nothing happened, and it is still owed")
	_, text = page(customer, "from=2013-01-01&to=2013-12-31")
	require.Contains(t, text, "There is nothing with this customer")
	code, text = page(stranger, "from=2014-03-01&to=2014-03-31")
	require.Equal(t, http.StatusNotFound, code)
	require.Contains(t, text, "PT Pelanggan", "the own customers can still be chosen")
	code, _ = page(customer, "from=March")
	require.Equal(t, http.StatusBadRequest, code)
}
