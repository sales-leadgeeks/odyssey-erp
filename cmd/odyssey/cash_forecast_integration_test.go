//go:build integration

package main

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// forecastSuite is a company with a bank account, whose treasurer looks after the forecast.
type forecastSuite struct {
	*httpSuite
	company, customer, supplier, bank, ledger, user int64
	c                                               *sweepClient
}

const forecastPath = "/finance/forecasting"

func newForecastSuite(t *testing.T, profile string) *forecastSuite {
	w := &forecastSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	w.company, w.customer, w.supplier = w.httpSuite.company("A")
	w.ledger = w.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Bank','ASSET',$2) RETURNING id`, "BK"+w.suffix[8:], w.company)
	w.bank = w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id,initial_balance) VALUES($1,'Main',$2,'IDR',$3,100000) RETURNING id`, w.company, w.suffix, w.ledger)
	w.user = w.httpSuite.user("treasurer", w.company, "finance.forecast.manage", "finance.forecast.view", "finance.ar.view", "finance.gl.view")
	w.httpSuite.user("controller", w.company, "finance.automation.manage")
	w.c = w.signIn("treasurer")
	return w
}

// rules saves the rules of the company with some fields changed.
func (w *forecastSuite) rules(change map[string]string) string {
	const page = "/finance/treasury/rules"
	c := w.signIn("controller")
	form, _ := formTo(w.t, c.do(http.MethodGet, page, nil, nil).Body.String(), page)
	for name, value := range change {
		form.Set(name, value)
	}
	_, said := c.tell(page, form)
	require.Contains(w.t, said, "The rules are saved")
	return said
}

func (w *forecastSuite) scenario() string {
	return w.text(`SELECT MIN(id)::text FROM forecast_scenarios WHERE company_id=$1`, w.company)
}

func (w *forecastSuite) refresh(scenario string) string {
	w.t.Helper()
	code, said := w.c.tell(forecastPath+"/refresh", url.Values{"scenario_id": {scenario}})
	require.Equal(w.t, http.StatusSeeOther, code, said)
	return said
}

// lines are those of the last forecast that begin with a kind, as "day amount certainty note".
func (w *forecastSuite) lines(kind string) string {
	w.t.Helper()
	return w.text(`SELECT COALESCE(STRING_AGG((l.expected_date-r.as_of)||' '||TRIM_SCALE(l.amount)||' '||LOWER(l.certainty)||RTRIM(' '||l.note),', ' ORDER BY l.expected_date,l.amount,l.id),'')
		FROM forecast_source_lines l JOIN forecast_runs r ON r.id=l.run_id WHERE r.id=(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1) AND l.source_type=$2`, w.company, kind)
}

// remark is what the last forecast says under a code, as "count amount".
func (w *forecastSuite) remark(code string) string {
	w.t.Helper()
	return w.text(`SELECT COALESCE((SELECT (m->>'count')||' '||COALESCE(m->'amounts'->>'IDR','-') FROM forecast_runs r CROSS JOIN JSONB_ARRAY_ELEMENTS(r.remarks) m WHERE r.id=(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1) AND m->>'code'=$2),'')`, w.company, code)
}

func (w *forecastSuite) balances() string {
	w.t.Helper()
	return w.text(`SELECT r.status||' '||(SELECT TRIM_SCALE(SUM(b.opening_balance)) FROM forecast_daily_buckets b WHERE b.run_id=r.id AND b.bucket_date=r.as_of)||' to '||TRIM_SCALE(r.lowest) FROM forecast_runs r WHERE r.id=(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1)`, w.company)
}

func (w *forecastSuite) invoice(total string, due int) int64 {
	return w.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('FC-'||nextval('ar_invoices_id_seq')||$1,$2,'IDR',$3::numeric,$3::numeric,'POSTED',CURRENT_DATE+$4::int,NOW()-INTERVAL '90 days') RETURNING id`, w.suffix, w.customer, total, due)
}

func (w *forecastSuite) bill(total string, due int) int64 {
	return w.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at) VALUES('FB-'||nextval('ap_invoices_id_seq')||$1,$2,$3,'IDR',$4::numeric,$4::numeric,'POSTED',CURRENT_DATE+$5::int) RETURNING id`, w.suffix, w.supplier, w.company, total, due)
}

// stated is a row of a statement that waits for somebody; recorded an entry of the program itself.
func (w *forecastSuite) stated(amount string, day int) string {
	run := w.id(`INSERT INTO statement_import_runs(company_id,bank_account_id,filename,content_hash) VALUES($1,$2,'x.csv',$3) RETURNING id`, w.company, w.bank, uuid.NewString())
	return w.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status,import_run_id) VALUES($1,CURRENT_DATE+$2::int,$3::numeric,'row','PENDING',$4) RETURNING id::text`, w.bank, day, amount, run)
}

func (w *forecastSuite) recorded(amount string, day int) string {
	return w.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,CURRENT_DATE+$2::int,$3::numeric,'entry','CLEARED') RETURNING id::text`, w.bank, day, amount)
}

// TestATreasurerUsesTheForecast goes the whole way: from the rule that switches it on, over scenarios, to the notice.
func TestATreasurerUsesTheForecast(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, _ *httpSuite, inCompany bool) {
		profile := map[bool]string{true: "v0.11-finance", false: "full"}[inCompany]
		w := newForecastSuite(t, profile)
		other, _, _ := w.httpSuite.company("B")
		w.httpSuite.user("viewer", w.company, "finance.forecast.view")
		w.httpSuite.user("nobody", w.company, "finance.gl.view")
		w.httpSuite.user("elsewhere", other, "finance.forecast.manage")
		w.httpSuite.user("second", w.company, "finance.forecast.manage")
		viewer, nobody, elsewhere := w.signIn("viewer"), w.signIn("nobody"), w.signIn("elsewhere")
		get := func(c *sweepClient, path string) string {
			t.Helper()
			answer := c.do(http.MethodGet, path, nil, nil)
			require.Equal(t, http.StatusOK, answer.Code, path)
			return answer.Body.String()
		}
		owed := w.invoice("30000", 3)
		w.bill("50000", 2)

		// Before it is switched on, the page says so. Switching it on makes a scenario.
		require.Contains(t, get(w.c, forecastPath), "The cash forecast is not switched on")
		require.Contains(t, w.rules(map[string]string{"forecast": "on", "forecast_weeks": "4"}), `name="vat_due_day"`)
		w.rules(map[string]string{"forecast_weeks": "4"})
		require.Equal(t, "Utama (Main)", w.text(`SELECT STRING_AGG(name,',') FROM forecast_scenarios WHERE company_id=$1`, w.company), "one, however often the rules are saved")
		main := w.scenario()
		require.Contains(t, get(w.c, forecastPath), "There is no forecast yet")
		require.Contains(t, get(w.c, "/"), `href="`+forecastPath+`"`, "in the menu")
		require.NotContains(t, get(nobody, "/"), `href="`+forecastPath+`"`)

		// The treasurer refreshes it and sees what it is made of.
		page := w.refresh(main)
		require.Contains(t, page, "The forecast is refreshed")
		require.Equal(t, "COMPLETED 100000 to 50000", w.balances())
		require.Contains(t, page, "50.000,00")
		require.Contains(t, page, "Per minggu / By week")
		require.Contains(t, page, "Accounts without a movement for more than a week")
		require.Equal(t, "28", w.text(`SELECT COUNT(*)::text FROM forecast_daily_buckets b JOIN forecast_runs r ON r.id=b.run_id WHERE r.company_id=$1`, w.company))
		detail := forecastPath + "/detail?scenario=" + main + "&to=" + shared.BusinessToday().AddDate(0, 0, 10).Format(time.DateOnly)
		require.Contains(t, get(w.c, detail), fmt.Sprintf(`href="/finance/ar/invoices/%d"`, owed))
		require.Contains(t, get(w.c, detail), "FB-")
		require.NotContains(t, get(w.c, detail), `href="/finance/ap/invoices/`, "who may not open payables gets no link to them")
		require.NotContains(t, get(viewer, detail), `href="/finance/ar/invoices/`)
		require.Contains(t, get(w.c, forecastPath+"?by=day&currency=IDR&money=committed&scenario="+main), "Per hari / By day")

		// Others see it, or do not, and change nothing.
		require.Contains(t, get(viewer, forecastPath+"/payments"), "There are no such payments")
		require.NotContains(t, get(viewer, forecastPath), `action="/finance/forecasting/refresh"`)
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, forecastPath+"/refresh", url.Values{"scenario_id": {main}}, nil).Code)
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, forecastPath+"/scenarios", url.Values{"name": {"x"}}, nil).Code)
		require.Equal(t, http.StatusForbidden, nobody.do(http.MethodGet, forecastPath, nil, nil).Code)
		for _, path := range []string{"?scenario=" + main, "/scenarios/" + main, "/detail?scenario=" + main, "/actuals?scenario=" + main, "/compare?a=" + main, "/export.csv?scenario=" + main} {
			require.Equal(t, http.StatusNotFound, elsewhere.do(http.MethodGet, forecastPath+path, nil, nil).Code, path)
		}
		require.Equal(t, http.StatusBadRequest, elsewhere.do(http.MethodPost, forecastPath+"/refresh", url.Values{"scenario_id": {main}}, nil).Code, "a field of a form names it")

		// Adjustments, once and again and again. The page of before counts once.
		one := forecastPath + "/scenarios/" + main
		add := func(change url.Values) (int, string) {
			form, _ := formTo(t, get(w.c, one), one+"/adjustments")
			for name, values := range change {
				form[name] = values
			}
			return w.c.tell(one+"/adjustments", form)
		}
		tomorrow := shared.BusinessToday().AddDate(0, 0, 1)
		rent := url.Values{"description": {"=Rent"}, "amount": {"10000"}, "direction": {"out"}, "date": {tomorrow.Format(time.DateOnly)}, "every": {"WEEK"}, "until": {tomorrow.AddDate(0, 0, 14).Format(time.DateOnly)}, "certainty": {"COMMITTED"}}
		code, said := add(rent)
		require.Equal(t, http.StatusSeeOther, code, said)
		require.Contains(t, said, "=Rent")
		require.Contains(t, said, "every week")
		require.Contains(t, get(w.c, forecastPath), "The adjustments of this scenario have changed")
		form, _ := formTo(t, get(w.c, one), one+"/adjustments")
		for name, value := range map[string]string{"description": "Loan", "amount": "5000", "direction": "in", "every": "MONTH"} {
			form.Set(name, value)
		}
		w.c.tell(one+"/adjustments", form)
		_, said = w.c.tell(one+"/adjustments", form)
		require.Contains(t, said, "recorded already")
		require.Equal(t, "2", w.text(`SELECT COUNT(*)::text FROM forecast_adjustments WHERE company_id=$1`, w.company))
		for field, wrong := range map[string]string{"amount": "0", "currency": "JPY", "date": "tomorrow", "description": " ", "until": "2020-01-01"} {
			change := url.Values{}
			for name, values := range rent {
				change[name] = values
			}
			change.Set(field, wrong)
			code, said = add(change)
			require.Equal(t, http.StatusUnprocessableEntity, code, field)
			require.Contains(t, said, `role="alert"`, field)
		}
		_, said = add(url.Values{"description": {"kept"}, "amount": {"30.000"}})
		require.Contains(t, said, `value="kept"`)
		require.Contains(t, said, "is unclear")
		w.refresh(main)
		require.Equal(t, "0 5000 probable, 1 -10000 committed, 8 -10000 committed, 15 -10000 committed", w.lines("MANUAL_ADJUSTMENT"))
		require.NotContains(t, get(w.c, forecastPath), "The adjustments of this scenario have changed")

		// Changing and removing one leaves a trail, and nobody undoes what a colleague has changed.
		loan := w.text(`SELECT id::text FROM forecast_adjustments WHERE company_id=$1 AND description='Loan'`, w.company)
		change := forecastPath + "/adjustments/" + loan
		require.Equal(t, http.StatusNotFound, elsewhere.do(http.MethodGet, change, nil, nil).Code)
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, change+"/remove", nil, nil).Code)
		form, _ = formTo(t, get(w.c, change), change)
		require.Equal(t, "in 5000 MONTH", form.Get("direction")+" "+form.Get("amount")+" "+form.Get("every"))
		stale := url.Values{}
		for name, values := range form {
			stale[name] = values
		}
		form.Set("amount", "7000")
		_, said = w.c.tell(change, form)
		require.Contains(t, said, "7.000,00")
		stale.Set("amount", "9000")
		code, said = w.c.tell(change, stale)
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Contains(t, said, "changed since you opened")
		_, said = w.c.tell(change+"/remove", nil)
		require.NotContains(t, said, "Loan")
		require.Equal(t, http.StatusNotFound, w.c.do(http.MethodPost, change+"/remove", nil, nil).Code)
		require.Equal(t, "create create update delete 5000 7000", w.text(`SELECT STRING_AGG(action,' ' ORDER BY id)||' '||(SELECT (meta->'before'->>'amount')||' '||(meta->'after'->>'amount') FROM audit_logs WHERE action='update' AND entity='forecast_adjustment' AND company_id=$1) FROM audit_logs WHERE entity='forecast_adjustment' AND company_id=$1`, w.company))

		// A second scenario begins with the adjustments of the first, and is compared with it.
		_, said = w.c.tell(forecastPath+"/scenarios", url.Values{"name": {"Careful"}, "from_scenario_id": {main}})
		require.Contains(t, said, "=Rent")
		careful := w.text(`SELECT id::text FROM forecast_scenarios WHERE company_id=$1 AND name='Careful'`, w.company)
		code, said = w.c.tell(forecastPath+"/scenarios", url.Values{"name": {"careful"}})
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Contains(t, said, "a scenario of this name already")
		w.c.tell(forecastPath+"/scenarios/"+careful+"/adjustments", url.Values{"description": {"Fine"}, "amount": {"15000"}, "currency": {"IDR"}, "date": {tomorrow.Format(time.DateOnly)}, "certainty": {"PROBABLE"}})
		code, said = w.c.tell(forecastPath+"/refresh", url.Values{"scenario_id": {main, careful}})
		require.Equal(t, http.StatusSeeOther, code)
		require.Contains(t, said, "Compare scenarios")
		require.Contains(t, said, "-15.000,00")
		require.NotContains(t, get(w.c, forecastPath+"/compare?a="+main+"&b="+careful+"&money=committed"), "-15.000,00", "a fine that may come")

		// Below the limit each treasurer gets one notice, however often it is refreshed, and another one only after a
		// forecast was above it.
		notices := func() string {
			return w.text(`SELECT COUNT(*)||' for '||COUNT(DISTINCT recipient_id)||' in '||COUNT(DISTINCT url) FROM notifications WHERE type='cash_forecast_low' AND url LIKE $1`, "%company="+fmt.Sprint(w.company))
		}
		limit := func(amount string) {
			t.Helper()
			page := forecastPath + "/scenarios/" + main
			form, _ := formTo(t, get(w.c, page), page)
			form.Set("warn_below", amount)
			_, said := w.c.tell(page, form)
			require.Contains(t, said, "The scenario is saved")
		}
		require.Equal(t, "0 for 0 in 0", notices(), "off without a limit")
		limit("45000")
		require.Equal(t, "0 for 0 in 0", notices(), "the forecast tells")
		w.refresh(main)
		w.refresh(main)
		require.Equal(t, "2 for 2 in 1", notices(), "the lowest is 40000")
		require.Contains(t, w.text(`SELECT MIN(body) FROM notifications WHERE type='cash_forecast_low' AND url LIKE $1`, "%company="+fmt.Sprint(w.company)), "IDR 40.000,00 on ")
		w.recorded("20000", 0)
		w.refresh(main)
		w.recorded("-20000", 0)
		require.Equal(t, "2 for 2 in 1", notices())
		w.refresh(main)
		require.Equal(t, "4 for 2 in 1", notices(), "it fell again")

		// A currency without a rate fails the run with a reason, and the last good forecast stays.
		euro := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Far','E'||$2,'XTS',$3) RETURNING id`, w.company, w.suffix, w.ledger)
		require.Contains(t, w.refresh(main), "The forecast is refreshed", "an empty account needs no rate")
		w.exec(`UPDATE bank_accounts SET initial_balance=5 WHERE id=$1`, euro)
		said = w.refresh(main)
		require.Contains(t, said, "The last refresh failed")
		require.Contains(t, said, "There is no rate for XTS that holds today")
		require.Contains(t, said, "Per minggu / By week")
		w.exec(`UPDATE bank_accounts SET initial_balance=0 WHERE id=$1`, euro)
		w.refresh(main)

		// While somebody refreshes it, nobody else does. One that was broken off is forgotten.
		busy := w.id(`INSERT INTO forecast_runs(company_id,scenario_id,status) VALUES($1,$2::bigint,'PENDING') RETURNING id`, w.company, main)
		require.Contains(t, w.refresh(main), "This forecast is being made")
		w.exec(`UPDATE forecast_runs SET created_at=NOW()-INTERVAL '6 minutes' WHERE id=$1`, busy)
		require.Contains(t, w.refresh(main), "The forecast is refreshed")

		require.Equal(t, 2, w.atOnce("treasurer", forecastPath+"/refresh", url.Values{"scenario_id": {main}}))
		require.Equal(t, "0", w.text(`SELECT COUNT(*)::text FROM forecast_runs WHERE company_id=$1 AND status='PENDING' AND id<>$2`, w.company, busy))

		// Exports: a name that looks like a formula is text.
		answer := w.c.do(http.MethodGet, forecastPath+"/export.csv?what=lines&scenario="+main, nil, nil)
		require.Contains(t, answer.Header().Get("Content-Disposition"), ".csv")
		rows, err := csv.NewReader(answer.Body).ReadAll()
		require.NoError(t, err)
		var rents int
		for _, row := range rows {
			require.False(t, strings.HasPrefix(row[3], "="), row)
			if row[3] == "'=Rent" {
				require.Equal(t, "-10000.00", row[6])
				rents++
			}
		}
		require.Equal(t, 3, rents)
		rows, err = csv.NewReader(w.c.do(http.MethodGet, forecastPath+"/export.csv?by=day&scenario="+main, nil, nil).Body).ReadAll()
		require.NoError(t, err)
		require.Len(t, rows, 29)
		require.Equal(t, "100000.00", rows[1][3])
		book := w.c.do(http.MethodGet, forecastPath+"/export.xlsx?scenario="+main, nil, nil)
		files, err := zip.NewReader(bytes.NewReader(book.Body.Bytes()), int64(book.Body.Len()))
		require.NoError(t, err)
		var sheets string
		for _, file := range files.File {
			if strings.HasPrefix(file.Name, "xl/worksheets/") {
				content, err := file.Open()
				require.NoError(t, err)
				text, err := io.ReadAll(content)
				require.NoError(t, err)
				sheets += string(text)
			}
		}
		require.Contains(t, sheets, "=Rent")
		require.NotContains(t, sheets, "<f>")

		// Switched off, it stays as it was.
		_, said = w.c.tell(forecastPath+"/scenarios/"+careful+"/remove", nil)
		require.Contains(t, said, "The scenario is removed")
		_, said = w.c.tell(forecastPath+"/scenarios/"+main+"/remove", nil)
		require.Contains(t, said, "The last scenario cannot be removed")
		w.exec(`UPDATE finance_automation_settings SET cash_forecast_enabled=FALSE WHERE company_id=$1`, w.company)
		_, said = w.c.tell(forecastPath+"/refresh", url.Values{"scenario_id": {main}})
		require.Contains(t, said, "The forecast is switched off")
	})
	// Where payment batches have no pages, there is no forecast either.
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("C")
	f.user("treasurer", company, "finance.forecast.manage", "finance.gl.view")
	c := f.signIn("treasurer")
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, forecastPath, nil, nil).Code)
	require.NotContains(t, c.do(http.MethodGet, "/", nil, nil).Body.String(), forecastPath)
}

// TestTheForecastReadsTheBooks looks at each kind of money, and at what could count twice or not at all.
func TestTheForecastReadsTheBooks(t *testing.T) {
	w := newForecastSuite(t, "full")
	w.rules(map[string]string{"forecast": "on", "forecast_overdue_days": "20", "vat_due_day": "31", "withheld_tax_due_day": "20", "contributions_due_day": "5"})
	main := w.scenario()
	today := shared.BusinessToday()
	nextMonth := today.AddDate(0, 0, 1-today.Day()).AddDate(0, 1, 0)
	inDays := func(day time.Time) int { return int(day.Sub(today) / (24 * time.Hour)) }
	empty := func() {
		t.Helper()
		w.refresh(main)
		require.Equal(t, "COMPLETED 100000 to 100000", w.balances(), "each part leaves the books as they were")
	}
	empty()

	t.Run("the bank", func(t *testing.T) {
		// A transfer that was recorded and that the statement shows too is there once; another row of the same amount
		// is other money. An entry for a later day is expected on that day.
		w.recorded("-3000", -2)
		w.stated("-3000", -1)
		w.stated("-3000", 0)
		w.stated("400", 0)
		w.recorded("-700", 5)
		w.refresh(main)
		require.Equal(t, "COMPLETED 94400 to 93700", w.balances())
		require.Equal(t, "0 3000 committed TWICE", w.lines("BANK_TWICE"))
		require.Equal(t, "5 -700 committed", w.lines("BANK_MOVEMENT"))
		require.Equal(t, "1 -3000.00", w.remark("WAITING_OUT"))
		require.Equal(t, "1 400.00", w.remark("WAITING_IN"))
		// Matched, the row is gone from the balance.
		w.exec(`UPDATE bank_transactions SET status='MATCHED',same_as=(SELECT id FROM bank_transactions WHERE bank_account_id=$1 AND amount=-3000 AND import_run_id IS NULL) WHERE id=(SELECT id FROM bank_transactions WHERE bank_account_id=$1 AND amount=-3000 AND import_run_id IS NOT NULL ORDER BY date LIMIT 1)`, w.bank)
		w.refresh(main)
		require.Equal(t, "COMPLETED 94400 to 93700", w.balances())
		require.Empty(t, w.remark("TWICE"))
		w.exec(`UPDATE bank_transactions SET same_as=NULL WHERE bank_account_id=$1`, w.bank)
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)
		old := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id,initial_balance,is_active) VALUES($1,'Old','O'||$2,'IDR',$3,900,FALSE) RETURNING id`, w.company, w.suffix, w.ledger)
		w.refresh(main)
		require.Equal(t, "COMPLETED 100000 to 100000", w.balances())
		require.Equal(t, "1 900.00", w.remark("ACCOUNT_OFF"))
		w.exec(`DELETE FROM bank_accounts WHERE id=$1`, old)
		empty()
	})

	t.Run("customers", func(t *testing.T) {
		// What is late is only probable, and what is very late does not count.
		w.invoice("1000", 10)
		late, lost := w.invoice("2000", -20), w.invoice("4000", -21)
		w.refresh(main)
		require.Equal(t, "0 2000 probable, 10 1000 committed", w.lines("OPEN_AR"))
		require.Equal(t, "1 4000.00", w.remark("TOO_LATE"))
		// Money of the customer that is unused pays the oldest first.
		w.exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,currency,on_account,bank_account_id) VALUES('FP'||$1,$2,4500,NOW()-INTERVAL '40 days','IDR',TRUE,$3)`, w.suffix, late, w.bank)
		w.refresh(main)
		require.Equal(t, "0 1500 probable CREDIT, 10 1000 committed", w.lines("OPEN_AR"))
		require.Equal(t, "2 4500.00", w.remark("CREDIT_IN"))
		w.exec(`DELETE FROM ar_payments WHERE company_id=$1`, w.company)
		// A row of the statement that nobody has booked is that invoice, as far as anybody can tell.
		w.stated("1000", 0)
		w.refresh(main)
		require.Equal(t, "0 2000 probable", w.lines("OPEN_AR"))
		require.Equal(t, "1 1000.00", w.remark("ARRIVED"))
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)
		// One that is due in the first hours after the last day is not of these weeks, and breaks nothing.
		w.exec(`UPDATE ar_invoices SET due_at=(CURRENT_DATE+91)::timestamptz+INTERVAL '1 hour' WHERE id=$1`, lost)
		w.refresh(main)
		require.Equal(t, "COMPLETED 100000 to 102000", w.balances())
		// Orders without an invoice are probable, after the days that the customer has.
		w.exec(`UPDATE customers SET payment_terms_days=14 WHERE id=$1`, w.customer)
		order := w.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,expected_delivery_date,status,total_amount,created_by) VALUES('SO'||$1,$2,$3,CURRENT_DATE,CURRENT_DATE+2,'CONFIRMED',500,$4) RETURNING id`, w.suffix, w.company, w.customer, w.user)
		w.exec(`UPDATE sales_orders SET total_amount=500 WHERE id=$1`, order)
		w.refresh(main)
		require.Equal(t, "16 500 probable", w.lines("SALES_ORDER"))
		w.exec(`UPDATE ar_invoices SET so_id=$2 WHERE id=$1`, late, order)
		w.refresh(main)
		require.Empty(t, w.lines("SALES_ORDER"), "the invoice has taken its place")
		w.exec(`DELETE FROM ar_invoices WHERE company_id=$1`, w.company)
		w.exec(`DELETE FROM sales_orders WHERE company_id=$1`, w.company)
		empty()
	})

	t.Run("suppliers", func(t *testing.T) {
		clerk, _ := w.everything("clerk", w.company)
		tax := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, "PF"+w.suffix[8:])
		kind := w.withholding(w.company, clerk, tax, 200)
		// A supplier of all companies: the invoice says whose it is.
		w.exec(`UPDATE suppliers SET company_id=NULL,tax_id='0123456789012345' WHERE id=$1`, w.supplier)
		bill := w.bill("1000", 40)
		w.exec(`UPDATE ap_invoices SET withholding_type_id=$2 WHERE id=$1`, bill, kind)
		due := today.AddDate(0, 0, 40)
		taxDay := due.AddDate(0, 0, 1-due.Day()).AddDate(0, 1, 19)
		w.refresh(main)
		require.Equal(t, "40 -980 committed", w.lines("POSTED_AP"))
		withheld := fmt.Sprintf("%d -20 committed WITHHELD", inDays(taxDay))
		require.Equal(t, withheld, w.lines("TAX_OBLIGATION"), "the tax goes to the tax office, on the 20th of the month after")
		w.exec(`UPDATE ap_invoices SET withholding_type_id=NULL WHERE id=$1`, bill)

		// A batch that goes through a provider has the invoice in its place until it is paid.
		batch := w.id(`INSERT INTO treasury_payment_batches(company_id,reference_code,status,currency,total_amount,proposed_by,approved_at) VALUES($1,'B'||$2,'DRAFT','IDR',600,$3,NOW()) RETURNING id`, w.company, w.suffix, w.user)
		account := w.id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,currency,verification_status,created_by,effective_from) VALUES($1,$2,'Bank','1','IDR','VERIFIED',$3,NOW()) RETURNING id`, w.company, w.supplier, w.user)
		item := w.id(`INSERT INTO treasury_payment_batch_items(batch_id,supplier_id,bank_account_id,amount,ap_invoice_id) VALUES($1,$2,$3,600,$4) RETURNING id`, batch, w.supplier, account, bill)
		w.refresh(main)
		require.Equal(t, "40 -1000 committed", w.lines("POSTED_AP"), "a draft has promised nothing")
		for _, status := range []string{"APPROVED", "PROCESSING", "EXPORTED"} {
			w.exec(`UPDATE treasury_payment_batches SET status=$2 WHERE id=$1`, batch, status)
			w.refresh(main)
			require.Equal(t, "0 -600 committed", w.lines("APPROVED_PAYMENT"), status)
			require.Equal(t, "40 -400 committed", w.lines("POSTED_AP"), status)
		}
		w.exec(`DELETE FROM treasury_payment_batch_items WHERE id=$1`, item)
		w.exec(`DELETE FROM treasury_payment_batches WHERE id=$1`, batch)
		w.exec(`DELETE FROM treasury_supplier_bank_accounts WHERE id=$1`, account)

		// Money out that nobody has booked may be this invoice: it is probable only. A draft without an order as well.
		w.stated("-1000", 0)
		w.bill("70", 3)
		w.exec(`UPDATE ap_invoices SET status='DRAFT' WHERE company_id=$1 AND total=70`, w.company)
		w.refresh(main)
		require.Equal(t, "3 -70 probable DRAFT, 40 -1000 probable MAYBE_PAID", w.lines("POSTED_AP"))
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)
		w.exec(`DELETE FROM ap_invoices WHERE company_id=$1 AND total=70`, w.company)

		// A payment that names no bank account has left all the same, until the statement shows it.
		w.exec(`INSERT INTO ap_payments(number,ap_invoice_id,supplier_id,amount,paid_at,currency,company_id) VALUES('PX'||$1,$2,$3,1000,CURRENT_DATE-1,'IDR',$4)`, w.suffix, bill, w.supplier, w.company)
		w.exec(`INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) SELECT id,$2,1000 FROM ap_payments WHERE company_id=$1`, w.company, bill)
		w.refresh(main)
		require.Equal(t, "COMPLETED 99000 to 99000", w.balances())
		require.Equal(t, "0 -1000 committed", w.lines("UNSEEN_PAYMENT"))
		w.stated("-1000", 0)
		w.refresh(main)
		require.Equal(t, "COMPLETED 99000 to 99000", w.balances())
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)
		w.exec(`DELETE FROM ap_payments WHERE company_id=$1`, w.company)
		w.exec(`DELETE FROM ap_invoices WHERE company_id=$1`, w.company)

		// An order counts with its tax, less what was invoiced, by a line of it or by its header.
		product := w.product(w.company, "Cable")
		order := w.id(`INSERT INTO pos(number,supplier_id,status,currency,expected_date,company_id) VALUES('PO'||$1,$2,'APPROVED','IDR',CURRENT_DATE+6,$3) RETURNING id`, w.suffix, w.supplier, w.company)
		vat := w.id(`INSERT INTO taxes(code,name,rate) VALUES('V'||$1,'VAT',10) RETURNING id`, w.suffix)
		line := w.id(`INSERT INTO po_lines(po_id,product_id,qty,price,tax_id) VALUES($1,$2,10,100,$3) RETURNING id`, order, product, vat)
		w.refresh(main)
		require.Equal(t, "6 -1100 probable", w.lines("APPROVED_PO"))
		part := w.bill("440", 9)
		w.exec(`UPDATE ap_invoices SET subtotal=400 WHERE id=$1`, part)
		w.exec(`INSERT INTO ap_invoice_lines(ap_invoice_id,product_id,description,quantity,unit_price,subtotal,total,po_line_id) VALUES($1,$2,'x',4,100,400,440,$3)`, part, product, line)
		w.refresh(main)
		require.Equal(t, "6 -660 probable", w.lines("APPROVED_PO"))
		w.exec(`UPDATE ap_invoice_lines SET po_line_id=NULL WHERE ap_invoice_id=$1`, part)
		w.exec(`UPDATE ap_invoices SET po_id=$2 WHERE id=$1`, part, order)
		w.refresh(main)
		require.Equal(t, "6 -660 probable", w.lines("APPROVED_PO"))
		w.exec(`DELETE FROM ap_invoices WHERE company_id=$1`, w.company)
		w.exec(`DELETE FROM pos WHERE id=$1`, order)
		w.exec(`UPDATE suppliers SET company_id=$2 WHERE id=$1`, w.supplier, w.company)
		empty()
	})

	t.Run("people", func(t *testing.T) {
		policy := w.id(`INSERT INTO payroll_company_policies(rule_version_id,company_id,effective_from) SELECT id,$1,'2020-01-01' FROM payroll_rule_versions WHERE rule_type='TAX' LIMIT 1 RETURNING id`, w.company)
		employee := w.employee(w.company, "Budi")
		paid := today.AddDate(0, 0, -3)
		period := w.id(`INSERT INTO payroll_periods(company_id,code,starts_on,ends_on,pay_date) VALUES($1,'NOW',$2::date-30,$2::date,$2) RETURNING id`, w.company, paid)
		run := w.id(`INSERT INTO payroll_runs(run_uuid,company_id,period_id,tax_rule_version_id,bpjs_rule_version_id,company_policy_id,created_by) SELECT gen_random_uuid(),$1,$2,(SELECT MIN(id) FROM payroll_rule_versions WHERE rule_type='TAX'),(SELECT MIN(id) FROM payroll_rule_versions WHERE rule_type='BPJS'),$3,$4 RETURNING id`, w.company, period, policy, w.user)
		w.exec(`INSERT INTO payroll_run_lines(run_id,employee_id,ptkp_code,ter_category,base_salary,gross,employee_bpjs,employer_bpjs,pph21,net_pay) VALUES($1,$2,'TK/0','A',1000,1000,30,70,50,920)`, run, employee)
		w.exec(`UPDATE payroll_runs SET status='APPROVAL' WHERE id=$1`, run)
		w.refresh(main)
		require.Equal(t, "0 -920 probable DRAFT", w.lines("APPROVED_PAYROLL"), "late, and not approved yet")
		w.exec(`UPDATE payroll_runs SET status='POSTED',posted_at=NOW() WHERE id=$1`, run)

		// Tax and contributions follow in the month after the payday, as long as the ledger owes them.
		owes := func(kind string, amount int) {
			account := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, kind[:4]+w.suffix[8:])
			w.exec(`INSERT INTO payroll_account_mappings(company_id,mapping_type,account_id) VALUES($1,$2,$3)`, w.company, kind, account)
			entry := w.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT MAX(id),CURRENT_DATE,'SUITE','x',$1 FROM periods RETURNING id`, w.company)
			w.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,0,$4),($1,$3,$4,0)`, entry, account, w.ledger, amount)
		}
		owes("PPH21_PAYABLE", 50)
		owes("BPJS_PAYABLE", 60)
		w.refresh(main)
		require.Equal(t, "0 -920 committed", w.lines("APPROVED_PAYROLL"))
		month := paid.AddDate(0, 0, 1-paid.Day()).AddDate(0, 1, 0)
		want := map[int]string{inDays(month.AddDate(0, 0, 4)): "-60 committed", inDays(month.AddDate(0, 0, 19)): "-50 committed"}
		for day, line := range want {
			require.Contains(t, w.lines("TAX_OBLIGATION"), fmt.Sprintf("%d %s", max(day, 0), line), "40 of the 100 for BPJS were paid")
		}

		w.stated("-50", 0)
		w.refresh(main)
		require.Contains(t, w.lines("TAX_OBLIGATION"), "-50 probable MAYBE_PAID", "and the tax may be paid")
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)

		// Paid, the money is gone although the bank account does not know it yet.
		payment := w.id(`INSERT INTO payroll_payments(run_id,bank_account_id,paid_on,amount,created_by) VALUES($1,$2,CURRENT_DATE,920,$3) RETURNING id`, run, w.bank, w.user)
		w.refresh(main)
		require.Empty(t, w.lines("APPROVED_PAYROLL"))
		require.Contains(t, w.balances(), "COMPLETED 99080 ")
		w.stated("-920", 0)
		w.refresh(main)
		require.Contains(t, w.balances(), "COMPLETED 99080 ", "and gone once when it does")
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1`, w.bank)
		w.exec(`UPDATE payroll_payments SET undone_at=NOW(),undone_by=$2,undone_reason='x' WHERE id=$1`, payment, w.user)

		// Approved claims count together, and nobody is named.
		claim := w.id(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status) VALUES($1,$2,CURRENT_DATE,'Taxi',45,'PENDING') RETURNING id`, w.company, employee)
		w.refresh(main)
		require.Empty(t, w.lines("EXPENSE_CLAIM"))
		w.exec(`UPDATE hr_expense_claims SET status='APPROVED' WHERE id=$1`, claim)
		w.refresh(main)
		require.Equal(t, "0 -45 committed", w.lines("EXPENSE_CLAIM"))
		require.NotContains(t, w.c.do(http.MethodGet, forecastPath+"/detail", nil, nil).Body.String(), "Budi")
		w.exec(`DELETE FROM hr_expense_claims WHERE id=$1`, claim)
	})

	t.Run("the state", func(t *testing.T) {
		// VAT on purchases is taken off that on sales, and what was paid is not owed any more.
		company, _, _ := w.httpSuite.company("T")
		other := *w
		other.company = company
		other.exec(`UPDATE finance_automation_settings SET cash_forecast_enabled=TRUE,vat_due_day=31 WHERE company_id=$1`, company)
		scenario := other.text(`INSERT INTO forecast_scenarios(company_id,name) VALUES($1,'x') RETURNING id::text`, company)
		other.httpSuite.user("taxman", company, "finance.forecast.manage")
		other.c = other.signIn("taxman")
		out := other.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','LIABILITY') RETURNING id`, "VO"+w.suffix[8:])
		in := other.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "VI"+w.suffix[8:])
		ledger := other.id(`SELECT id FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id LIMIT 1`)
		month := other.id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$2,code,start_date,end_date FROM periods WHERE id=$1 ON CONFLICT (period_id,company_id) DO UPDATE SET name=EXCLUDED.name RETURNING id`, ledger, company)
		period := other.id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) ON CONFLICT (company_id,accounting_period_id) DO UPDATE SET status=tax_periods.status RETURNING id`, company, month)
		rule := other.id(`SELECT COALESCE((SELECT id FROM tax_rule_versions LIMIT 1),0)`)
		if rule == 0 {
			rule = other.id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,source_url,source_checksum,created_by) VALUES('VAT',$1,'2020-01-01','x','x',$2) RETURNING id`, "V"+w.suffix, w.user)
		}
		document := func(direction, category string, account, amount int64) {
			id := other.id(`INSERT INTO tax_documents(company_id,tax_period_id,rule_version_id,source_type,source_id,source_number,source_posted_at,document_kind,direction,issue_date,counterparty_name,counterparty_tax_id,taxable_base,vat_amount,gross_amount,source_hash,sign,created_by)
				VALUES($1,$2,$3,$4,nextval('ar_invoices_id_seq'),'x',NOW(),'INVOICE',$5,CURRENT_DATE,'x','x',0,$6,$6,'x',1,$7) RETURNING id`, company, period, rule, map[string]string{"OUTPUT": "AR_INVOICE", "INPUT": "AP_INVOICE"}[direction], direction, amount, w.user)
			other.exec(`INSERT INTO tax_ledger_entries(company_id,tax_period_id,category,tax_document_id,account_id,source_type,source_id,source_date,taxable_base,tax_amount,sign) SELECT company_id,tax_period_id,$2,id,$3,source_type,source_id,issue_date,0,vat_amount,1 FROM tax_documents WHERE id=$1`, id, category, account)
			entry := other.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) VALUES($1,CURRENT_DATE,'SUITE','x',$2) RETURNING id`, ledger, company)
			debit, credit := w.ledger, account
			if direction == "INPUT" {
				debit, credit = account, w.ledger
			}
			other.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,$4,0),($1,$3,0,$4)`, entry, debit, credit, amount)
		}
		document("OUTPUT", "VAT_OUTPUT", out, 1100)
		document("INPUT", "VAT_INPUT", in, 300)
		other.refresh(scenario)
		last := inDays(nextMonth.AddDate(0, 1, -1))
		require.Equal(t, fmt.Sprintf("%d -800 committed", last), other.lines("TAX_OBLIGATION"), "on the last day of the month after")
		entry := other.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) VALUES($1,CURRENT_DATE,'SUITE','paid',$2) RETURNING id`, ledger, company)
		other.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,500,0),($1,$3,0,500)`, entry, out, w.ledger)
		other.refresh(scenario)
		require.Equal(t, fmt.Sprintf("%d -300 committed", last), other.lines("TAX_OBLIGATION"))
		other.exec(`UPDATE tax_periods SET status='LOCKED',locked_at=NOW() WHERE id=$1`, period)
		other.refresh(scenario)
		require.Equal(t, fmt.Sprintf("%d -300 committed", last), other.lines("TAX_OBLIGATION"), "reported is not paid")
		// What else stands on the account belongs to no month that the program knows.
		entry = other.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) VALUES($1,CURRENT_DATE,'SUITE','opening',$2) RETURNING id`, ledger, company)
		other.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,9000,0),($1,$3,0,9000)`, entry, w.ledger, out)
		other.refresh(scenario)
		require.Equal(t, fmt.Sprintf("%d -800 committed", last), other.lines("TAX_OBLIGATION"))
	})
}

// TestTheTillIsInTheForecast expects card money on the day after it was taken.
func TestTheTillIsInTheForecast(t *testing.T) {
	f := newTillSuite(t)
	f.chosen("pos.card", "ASSET")
	f.user("treasurer", f.company, "finance.forecast.manage")
	w := &forecastSuite{httpSuite: f.httpSuite, company: f.company, c: f.signIn("treasurer")}
	w.exec(`UPDATE finance_automation_settings SET cash_forecast_enabled=TRUE WHERE company_id=$1`, w.company)
	scenario := w.text(`INSERT INTO forecast_scenarios(company_id,name) VALUES($1,'x') RETURNING id::text`, w.company)
	session := f.open(f.cashier, f.terminal, "0")
	for i, method := range []string{"CARD", "CASH"} {
		ticket := f.sell(f.cashier, session, f.line(f.a, 1))
		f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", ticket), pay(method, f.id(`SELECT (total*100)::bigint FROM pos_tickets WHERE id=$1`, ticket), fmt.Sprint("fc", i)))
	}
	w.refresh(scenario)
	require.Equal(t, w.text(`SELECT '1 '||TRIM_SCALE(p.amount)||' committed' FROM pos_payments p JOIN pos_tickets k ON k.id=p.ticket_id WHERE k.company_id=$1 AND p.method='CARD'`, w.company), w.lines("TILL_MONEY"), "and cash is in the drawer")
	w.exec(`UPDATE pos_tickets SET completed_at=NOW()-INTERVAL '40 days' WHERE company_id=$1`, w.company)
	w.refresh(scenario)
	require.Empty(t, w.lines("TILL_MONEY"))
	require.NotEmpty(t, w.remark("TILL_OLD"))
}

// TestForecastsAreComparedWithWhatCame looks back at the last week.
func TestForecastsAreComparedWithWhatCame(t *testing.T) {
	w := newForecastSuite(t, "full")
	w.rules(map[string]string{"forecast": "on"})
	main := w.scenario()
	w.invoice("9000", 1)
	w.bill("4000", 2)
	w.refresh(main)
	today := shared.BusinessToday()
	monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7-7)
	sunday := monday.AddDate(0, 0, -1)
	// The forecast of today was made on the Sunday before the last week.
	w.exec(`UPDATE forecast_source_lines l SET expected_date=l.expected_date-$2::int FROM forecast_runs r WHERE r.id=l.run_id AND r.company_id=$1`, w.company, int(today.Sub(sunday)/(24*time.Hour)))
	w.exec(`UPDATE forecast_runs SET as_of=$2 WHERE company_id=$1`, w.company, sunday)
	came := monday.AddDate(0, 0, 1)
	invoice := w.id(`SELECT id FROM ar_invoices WHERE company_id=$1`, w.company)
	w.exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,currency,bank_account_id) VALUES('FA'||$1,$2,7500,$3::date,'IDR',$4)`, w.suffix, invoice, came, w.bank)
	w.exec(`INSERT INTO ap_payments(number,supplier_id,amount,paid_at,currency,company_id) VALUES('FB'||$1,$2,4000,$3::date,'IDR',$4)`, w.suffix, w.supplier, came, w.company)
	w.exec(`INSERT INTO ap_payments(number,supplier_id,amount,paid_at,currency,company_id) VALUES('FC'||$1,$2,111,$3::date,'IDR',$4)`, w.suffix, w.supplier, today, w.company)
	w.stated("-250", int(came.Sub(today)/(24*time.Hour)))
	w.stated("-4000", int(came.Sub(today)/(24*time.Hour))) // which is the payment above
	w.refresh(main)                                        // the older forecast keeps its sums
	look := func() string {
		page := w.c.do(http.MethodGet, forecastPath+"/actuals", nil, nil)
		require.Equal(t, http.StatusOK, page.Code)
		return strings.Join(strings.Fields(strings.NewReplacer("<td>", " ", "</td>", " ", `<td class="numeric-right">`, " ").Replace(page.Body.String())), " ")
	}
	text := look()
	require.Contains(t, text, "Pelanggan / Customers 9.000,00 7.500,00 -1.500,00")
	require.Contains(t, text, "Pemasok / Suppliers -4.000,00 -4.000,00 0,00", "what was paid today is of another week")
	require.Equal(t, "sum", w.text(`SELECT STRING_AGG(DISTINCT l.source_ref,',') FROM forecast_source_lines l JOIN forecast_runs r ON r.id=l.run_id WHERE r.company_id=$1 AND r.as_of=$2`, w.company, sunday))
	require.Contains(t, text, "Bank rows that nobody has booked 0,00 -250,00 -250,00")
	require.Contains(t, text, "Without a forecast of the week before")
	// Of a row that somebody has linked to a payment, the rest is not booked.
	ago := int(came.Sub(today) / (24 * time.Hour))
	w.says(w.supplied("900", ago), "link", w.stated("-1500", ago))
	text = look()
	require.Contains(t, text, "Pemasok / Suppliers -4.000,00 -4.900,00 -900,00")
	require.Contains(t, text, "Bank rows that nobody has booked 0,00 -850,00 -850,00")
	require.Equal(t, http.StatusOK, w.c.do(http.MethodGet, forecastPath+"/actuals?money=committed&scenario="+main, nil, nil).Code)
}
