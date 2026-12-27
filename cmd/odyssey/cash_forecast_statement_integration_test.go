//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// payroll is a posted run with one employee for each net pay, whose pay day is so many days from now. Nobody pays tax.
func (w *forecastSuite) payroll(day int, nets ...int) int64 {
	run := w.draftPayroll(day, nets...)
	w.exec(`UPDATE payroll_runs SET status='POSTED',posted_at=NOW() WHERE id=$1`, run)
	return run
}

func (w *forecastSuite) draftPayroll(day int, nets ...int) (run int64) {
	policy := w.id(`WITH made AS (INSERT INTO payroll_company_policies(rule_version_id,company_id,effective_from) SELECT id,$1,'2020-01-01' FROM payroll_rule_versions WHERE rule_type='TAX' AND NOT EXISTS (SELECT 1 FROM payroll_company_policies WHERE company_id=$1) LIMIT 1 RETURNING id)
		SELECT id FROM made UNION ALL SELECT id FROM payroll_company_policies WHERE company_id=$1 LIMIT 1`, w.company)
	period := w.id(`INSERT INTO payroll_periods(company_id,code,starts_on,ends_on,pay_date) SELECT $1,'P'||(COUNT(p.id)+1),d,d+1,d FROM (SELECT CURRENT_DATE+$2::int AS d) x LEFT JOIN payroll_periods p ON p.company_id=$1 GROUP BY d RETURNING id`, w.company, day)
	run = w.id(`INSERT INTO payroll_runs(run_uuid,company_id,period_id,tax_rule_version_id,bpjs_rule_version_id,company_policy_id,created_by) SELECT gen_random_uuid(),$1,$2,(SELECT MIN(id) FROM payroll_rule_versions WHERE rule_type='TAX'),(SELECT MIN(id) FROM payroll_rule_versions WHERE rule_type='BPJS'),$3,$4 RETURNING id`, w.company, period, policy, w.user)
	for i, net := range nets {
		w.exec(`INSERT INTO payroll_run_lines(run_id,employee_id,ptkp_code,ter_category,base_salary,gross,net_pay) VALUES($1,$2,'TK/0','A',$3,$3,$3)`, run, w.employee(w.company, fmt.Sprintf("E%d-%d-", run, i)), net)
	}
	return run
}

// paid records that a payroll left the bank account on a day; it says how the program calls that payment.
func (w *forecastSuite) paid(run int64, day int) string {
	return fmt.Sprint("payroll:", w.id(`INSERT INTO payroll_payments(run_id,bank_account_id,paid_on,amount,created_by) SELECT $1,$2,CURRENT_DATE+$3::int,SUM(net_pay),$4 FROM payroll_run_lines WHERE run_id=$1 RETURNING id`, run, w.bank, day, w.user))
}

// supplied is a payment to the supplier that names no bank account.
func (w *forecastSuite) supplied(amount string, day int) string {
	return fmt.Sprint("supplier:", w.id(`INSERT INTO ap_payments(number,supplier_id,amount,paid_at,currency,company_id) VALUES('PS'||nextval('ap_invoices_id_seq')||$1,$2,$3::numeric,CURRENT_DATE+$4::int,'IDR',$5) RETURNING id`, w.suffix, w.supplier, amount, day, w.company))
}

// booked is a row of a statement that somebody has booked to an account.
func (w *forecastSuite) booked(amount string, day int, account int64) string {
	row := w.stated(amount, day)
	w.books(row, amount, account)
	return row
}

func (w *forecastSuite) books(row, amount string, account int64) {
	entry := w.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT MAX(id),CURRENT_DATE,'FINANCE.BANKING','x',$1 FROM periods RETURNING id`, w.company)
	w.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,-$4::numeric,0),($1,$3,0,-$4::numeric)`, entry, account, w.ledger, amount)
	w.exec(`UPDATE bank_transactions SET status='CLEARED',gl_journal_id=$2 WHERE id=$1`, row, entry)
}

func (w *forecastSuite) account(name, kind string) int64 {
	return w.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3,$4) RETURNING id`, name+w.suffix[8:], name, kind, w.company)
}

const paymentsPath = forecastPath + "/payments"

var (
	asSeen   = regexp.MustCompile(`name="as_seen" value="([^"]*)"`)
	shownRow = regexp.MustCompile(`name="shown" value="([^"]*)"`)
)

// form is the page of a payment as somebody fills it in: with an answer, and boxes at some rows.
func (w *forecastSuite) form(c *sweepClient, payment, answer string, rows ...string) url.Values {
	w.t.Helper()
	page := c.do(http.MethodGet, paymentsPath+"?payment="+payment, nil, nil)
	require.Equal(w.t, http.StatusOK, page.Code)
	seen := asSeen.FindStringSubmatch(page.Body.String())
	require.Len(w.t, seen, 2)
	form := url.Values{"payment": {payment}, "answer": {answer}, "row": rows, "as_seen": {seen[1]}}
	for _, row := range shownRow.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Add("shown", row[1])
	}
	return form
}

// says sends it, and returns the page after it.
func (w *forecastSuite) says(payment, answer string, rows ...string) string {
	w.t.Helper()
	_, said := w.c.tell(paymentsPath, w.form(w.c, payment, answer, rows...))
	require.Contains(w.t, said, "Recorded")
	return said
}

// each makes a company for a case, with 100,000 on its bank account.
func eachForecast(t *testing.T, name string, do func(t *testing.T, w *forecastSuite, opening func(want, why string))) {
	t.Run(name, func(t *testing.T) {
		w := newForecastSuite(t, "full")
		w.rules(map[string]string{"forecast": "on"})
		do(t, w, func(want, why string) {
			t.Helper()
			w.refresh(w.scenario())
			require.True(t, strings.HasPrefix(w.balances(), "COMPLETED "+want+" "), "%s: %s, not %s", why, w.balances(), want)
		})
	})
}

// TestAPaymentLeavesTheBalanceOnce: what is paid is gone from the opening balance once, whether the statement shows it
// already, in one row or in several, or not yet.
func TestAPaymentLeavesTheBalanceOnce(t *testing.T) {
	eachForecast(t, "the same amount a month ago", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		w.paid(w.payroll(-32, 920), -32)
		w.stated("-920", -32)
		w.paid(w.payroll(-1, 920), -1)
		opening("98160", "the second payroll is not on the statement yet")
		w.stated("-920", -1)
		opening("98160", "and now it is")
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
	})
	eachForecast(t, "the same amount for something else", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		w.booked("-5000", -20, w.account("RENT", "EXPENSE"))
		w.supplied("5000", -1)
		opening("90000", "the rent is another payment")
		w.stated("-5000", -1)
		opening("90000", "the bill was paid once")
	})
	eachForecast(t, "one row for each employee", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		payable := w.account("PAYABLE", "LIABILITY")
		w.exec(`INSERT INTO payroll_account_mappings(company_id,mapping_type,account_id) VALUES($1,'PAYROLL_PAYABLE',$2)`, w.company, payable)
		w.paid(w.payroll(-3, 300, 300, 300), -3)
		opening("99100", "not on the statement yet")
		w.booked("-300", -3, payable)
		w.booked("-300", -2, payable)
		opening("98500", "two of three can be anything")
		w.booked("-300", -2, payable)
		opening("99100", "all are there")
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
	})
	eachForecast(t, "claims that were paid together", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		payable, one, two := w.account("CLAIMS", "LIABILITY"), w.employee(w.company, "One"), w.employee(w.company, "Two")
		payment := w.id(`INSERT INTO expense_payments(company_id,bank_account_id,paid_on,amount,created_by) VALUES($1,$2,CURRENT_DATE-2,100,$3) RETURNING id`, w.company, w.bank, w.user)
		for _, claim := range []struct {
			employee int64
			amount   int
		}{{one, 40}, {two, 35}, {two, 25}} {
			w.exec(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status,posted_on,payable_account_id,payment_id) VALUES($1,$2,CURRENT_DATE-5,'Taxi',$3,'APPROVED',CURRENT_DATE-5,$4,$5)`, w.company, claim.employee, claim.amount, payable, payment)
		}
		opening("99900", "not on the statement yet")
		w.stated("-40", -2)
		w.stated("-60", -1)
		opening("99900", "a transfer for each employee")
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
	})
	eachForecast(t, "rows of a day that come to the same", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		w.supplied("1000", 0)
		w.stated("-400", -3)
		w.stated("-600", -3)
		opening("98000", "they are other money")
	})
	eachForecast(t, "rows before a payroll", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		w.paid(w.payroll(0, 5000, 5000, 5000), 0)
		w.stated("-5000", -3)
		w.stated("-5000", -2)
		opening("75000", "10,000 have left, and the 15,000 of today are not on the statement")
		require.Equal(t, "0 -15000 committed", w.lines("UNSEEN_PAYMENT"))
	})
	eachForecast(t, "the same every four days", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		for n := range 31 {
			if w.supplied("1000", -4*n); n > 0 {
				w.stated("-1000", -4*n)
			}
		}
		opening("69000", "30 have left, and that of today is not on the statement")
		require.Equal(t, "0 -1000 committed", w.lines("UNSEEN_PAYMENT"))
	})
}

// TestSomebodyLinksAPaymentToItsRows: what the program cannot tell is taken off and named, until somebody chooses the
// rows of the statement that are the payment.
func TestSomebodyLinksAPaymentToItsRows(t *testing.T) {
	eachForecast(t, "rows of other amounts", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		other, _, _ := w.httpSuite.company("B")
		w.httpSuite.user("viewer", w.company, "finance.forecast.view")
		w.httpSuite.user("manager", w.company, "finance.forecast.manage")
		w.httpSuite.user("elsewhere", other, "finance.forecast.manage", "finance.gl.view")
		viewer, manager, elsewhere, clerk := w.signIn("viewer"), w.signIn("manager"), w.signIn("elsewhere"), (*sweepClient)(nil)
		look := func(c *sweepClient, path string) string { return c.do(http.MethodGet, path, nil, nil).Body.String() }

		key := w.paid(w.payroll(-3, 900), -3)
		one, two, fee := w.stated("-450", -3), w.stated("-450", -1), w.stated("-7", -1)
		opening("98193", "the program cannot tell, and says so")
		require.Equal(t, "1 -900.00", w.remark("UNSEEN"))
		require.Contains(t, look(w.c, forecastPath), `href="`+paymentsPath+`"`)
		require.Contains(t, look(w.c, paymentsPath), "3 other rows to choose from")

		// Who may not see the statement does not see its rows here, and others see nothing at all.
		form := w.form(w.c, key, "link", one, two)
		for _, c := range []*sweepClient{viewer, manager} {
			require.NotContains(t, look(c, paymentsPath)+look(c, paymentsPath+"?payment="+key), one)
			require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, paymentsPath, form, nil).Code)
		}
		require.Contains(t, look(manager, paymentsPath), "also needs the permission finance.gl.view")
		require.NotContains(t, look(viewer, paymentsPath)+look(w.c, paymentsPath), "finance.gl.view")
		require.Equal(t, http.StatusNotFound, elsewhere.do(http.MethodPost, paymentsPath, form, nil).Code)
		require.Equal(t, http.StatusNotFound, elsewhere.do(http.MethodGet, paymentsPath+"?payment="+key, nil, nil).Code)
		require.NotContains(t, look(elsewhere, paymentsPath), key)
		foreign := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Theirs','T'||$2,'IDR',$3) RETURNING id`, other, w.suffix, w.ledger)
		theirs := w.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,CURRENT_DATE,-900,'row','PENDING') RETURNING id::text`, foreign)
		_, said := w.c.tell(paymentsPath, w.form(w.c, key, "link", theirs))
		require.Contains(t, said, "changed since you opened")
		_, said = w.c.tell(paymentsPath, w.form(w.c, key, "link"))
		require.Contains(t, said, "Choose the rows that are this payment")

		// One of them, and then both.
		said = w.says(key, "link", one)
		require.Contains(t, said, "Linked in part")
		require.Contains(t, said, "treasurer")
		require.Contains(t, look(w.c, forecastPath), "or somebody said something about a payment")
		opening("98643", "the rest is still taken off")
		_, said = w.c.tell(paymentsPath, form)
		require.Contains(t, said, "changed since you opened", "that page was of before")
		w.says(key, "link", one, two)
		opening("99093", "it has left once, and the fee is another payment")
		require.NotContains(t, look(w.c, paymentsPath), "Not found")
		w.says(key, "link", two)
		opening("98643", "a box that is empty is no link any more")
		w.says(key, "undo")
		opening("98193", "taken back")
		require.Equal(t, "update link 1, update link 2, update link 1, delete undo 0", w.text(`SELECT STRING_AGG(action||' '||(meta->>'answer')||' '||COALESCE(JSONB_ARRAY_LENGTH(NULLIF(meta->'rows','null')),0),', ' ORDER BY id) FROM audit_logs WHERE entity='forecast_payment_rows' AND company_id=$1`, w.company))
		require.NotEmpty(t, fee)

		// The import of the rows is undone.
		w.says(key, "link", one, two)
		w.stated("-1", 0)
		_, clerk = w.everything("clerk", w.company)
		for _, row := range []string{one, two, fee} {
			w.exec(`UPDATE statement_import_runs SET imported_by=$2 WHERE id=(SELECT import_run_id FROM bank_transactions WHERE id=$1)`, row, w.user)
			_, said = clerk.tell(w.text(`SELECT '/finance/banking/imports/'||import_run_id||'/undo' FROM bank_transactions WHERE id=$1`, row), nil)
			require.Contains(t, said, "Import undone")
		}
		opening("99099", "the payment is not on the statement any more")
		require.Contains(t, look(w.c, paymentsPath), "The row is gone")
		require.Contains(t, look(w.c, paymentsPath), "-450,00")
		for _, c := range []*sweepClient{viewer, manager} {
			require.Contains(t, look(c, paymentsPath), "The row is gone")
			require.NotContains(t, look(c, paymentsPath), "450,00", "it may be a salary")
		}

		// Its link ends when a row is not reconciled any more, and when the payment is undone.
		again := w.stated("-900", -20)
		_, said = clerk.tell("/finance/banking/transactions/"+again+"/reconcile", nil)
		require.NotContains(t, said, `role="alert"`)
		opening("98199", "too far from the payment")
		w.says(key, "link", again)
		require.NotContains(t, look(w.c, paymentsPath), "The row is gone", "what was said now takes its place")
		opening("99099", "linked")
		clerk.tell("/finance/banking/transactions/"+again+"/unreconcile", nil)
		opening("98199", "nobody knows again")
		require.Contains(t, look(w.c, paymentsPath), "not booked or reconciled any more")
		w.says(key, "link", again)
		w.exec(`UPDATE payroll_payments SET undone_at=NOW(),undone_by=$2,undone_reason='x' WHERE id=SPLIT_PART($1,':',2)::bigint`, key, w.user)
		require.Contains(t, look(w.c, paymentsPath), "The payment was undone")
		w.paid(w.id(`SELECT run_id FROM payroll_payments WHERE id=SPLIT_PART($1,':',2)::bigint`, key), -3)
		opening("98199", "a payroll that is recorded again is another payment")
		_, said = w.c.tell(paymentsPath, url.Values{"payment": {key}, "answer": {"undo"}})
		require.NotContains(t, said, "The payment was undone")
	})
	eachForecast(t, "none of these", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		key := w.supplied("5000", -2)
		w.stated("-5000", -1)
		opening("95000", "taken for the payment")
		require.Contains(t, w.says(key, "none"), "Tidak ada / No")
		opening("90000", "it was the rent")
		w.stated("-5000", 0)
		opening("90000", "its own row has come, of which nobody has said anything")
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
	})
	eachForecast(t, "the row of the second", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		first, second := w.supplied("5000", -3), w.supplied("5000", -2)
		row := w.stated("-5000", -3)
		opening("90000", "one row is one payment")
		left := func() string {
			return w.text(`SELECT STRING_AGG(l.source_ref,',') FROM forecast_source_lines l WHERE l.run_id=(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1) AND l.source_type='UNSEEN_PAYMENT'`, w.company)
		}
		require.Equal(t, strings.Replace(second, "supplier", "ap-payment", 1), left())
		w.says(second, "link", row)
		opening("90000", "and is not that of the first any more")
		require.Equal(t, strings.Replace(first, "supplier", "ap-payment", 1), left())
	})
	eachForecast(t, "a row that was booked as something else", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		key := w.supplied("5000", -2)
		row := w.booked("-5000", -1, w.account("RENT", "EXPENSE"))
		opening("90000", "the books say that it is the rent")
		require.Contains(t, w.c.do(http.MethodGet, paymentsPath, nil, nil).Body.String(), "booked as something else")
		w.says(key, "link", row)
		opening("95000", "somebody knows better")
	})
	eachForecast(t, "a row that is booked as something else later", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		key, row := w.supplied("5000", -2), w.stated("-5000", -20)
		opening("90000", "too far from the payment")
		w.says(key, "link", row)
		opening("95000", "linked while it waits")
		w.books(row, "-5000", w.account("RENT", "EXPENSE"))
		opening("90000", "now the books say that it is the rent")
		require.Contains(t, w.c.do(http.MethodGet, paymentsPath, nil, nil).Body.String(), "booked as something else later")
		w.says(key, "link", row)
		opening("95000", "somebody has seen that, and says it again")
	})
	eachForecast(t, "a bill in another currency", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		defer w.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='XTS'`) // all companies share the rates
		w.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','XTS',CURRENT_DATE,100,'MANUAL',NOW()) ON CONFLICT DO NOTHING`)
		key := w.supplied("10", -2)
		w.exec(`UPDATE ap_payments SET currency='XTS' WHERE company_id=$1`, w.company)
		lowest := func() string {
			w.refresh(w.scenario())
			return w.text(`SELECT status||' '||TRIM_SCALE(lowest) FROM forecast_runs WHERE id=(SELECT MAX(id) FROM forecast_runs WHERE company_id=$1)`, w.company)
		}
		page := func() string { return w.c.do(http.MethodGet, paymentsPath+"?payment="+key, nil, nil).Body.String() }
		require.Contains(t, page(), "There are no rows to choose")
		row := w.stated("-1000", -1)
		require.Equal(t, "COMPLETED 98000", lowest(), "1,000 have left, and the 10 are worth as much")
		require.NotContains(t, page(), "There are no rows to choose")
		require.Contains(t, page(), "IDR -1.000,00")
		w.says(key, "link", row)
		require.Equal(t, "COMPLETED 99000", lowest(), "they are the same money")
	})
	eachForecast(t, "an entry that somebody has made", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		key, entry := w.supplied("5000", -2), w.recorded("-5000", -1)
		opening("90000", "the program does not know what the entry is")
		page := func(path string) string { return w.c.do(http.MethodGet, path, nil, nil).Body.String() }
		require.Contains(t, page(paymentsPath), "recorded by hand")
		w.says(key, "link", entry)
		opening("95000", "it is the payment")

		// The statement comes, and somebody links its row before it is matched with the entry.
		w.says(key, "undo")
		row := w.stated("-5000", 0)
		w.says(key, "link", row)
		_, clerk := w.everything("clerk", w.company)
		clerk.tell("/finance/banking/transactions/"+row+"/reconcile", url.Values{"same_as": {entry}})
		require.Equal(t, "MATCHED", w.text(`SELECT status FROM bank_transactions WHERE id=$1`, row))
		opening("90000", "the row does not count any more")
		require.Contains(t, page(paymentsPath), "if that is this payment, choose the entry")
		w.says(key, "link", entry)
		opening("95000", "the entry counts in its place")
	})
	eachForecast(t, "an account that is switched off", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		old := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Old','O'||$2,'IDR',$3) RETURNING id`, w.company, w.suffix, w.ledger)
		w.bank = old
		w.paid(w.payroll(-3, 920), -3)
		opening("99080", "not on the statement yet")
		w.exec(`UPDATE bank_accounts SET is_active=FALSE WHERE id=$1`, old)
		opening("100000", "the balance of that account does not count, and what has left it neither")
		require.Contains(t, w.c.do(http.MethodGet, paymentsPath, nil, nil).Body.String(), "Account switched off")
	})
	eachForecast(t, "one row for two payments", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		one, two, three := w.supplied("900", -2), w.supplied("600", -2), w.supplied("100", -2)
		row := w.stated("-1500", -1)
		opening("96900", "the bank took two of them out together")
		w.says(one, "link", row)
		w.says(two, "link", row)
		opening("98400", "the third is not in it")
		_, said := w.c.tell(paymentsPath, w.form(w.c, three, "link", row))
		require.Contains(t, said, "changed since you opened", "nothing is left of the row")
	})
}

// TestMoneyThatMayBePaid: a row that nobody has booked may be any of what is still to be paid. That counts all the
// same, and the forecast says that it may be paid.
func TestMoneyThatMayBePaid(t *testing.T) {
	w := newForecastSuite(t, "full")
	w.rules(map[string]string{"forecast": "on"})
	main := w.scenario()
	w.payroll(2, 500, 700)
	w.payroll(4, 310, 320, 330)
	batch := w.id(`INSERT INTO treasury_payment_batches(company_id,reference_code,status,currency,total_amount,proposed_by,approved_at) VALUES($1,'B'||$2,'EXPORTED','IDR',650,$3,NOW()) RETURNING id`, w.company, w.suffix, w.user)
	account := w.id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,currency,verification_status,created_by,effective_from) VALUES($1,$2,'Bank','1','IDR','VERIFIED',$3,NOW()) RETURNING id`, w.company, w.supplier, w.user)
	for _, amount := range []string{"600", "50"} {
		w.exec(`INSERT INTO treasury_payment_batch_items(batch_id,supplier_id,bank_account_id,amount,ap_invoice_id) VALUES($1,$2,$3,$4::numeric,$5)`, batch, w.supplier, account, amount, w.bill(amount, 9))
	}
	employee := w.employee(w.company, "Budi")
	for _, amount := range []string{"45", "55"} {
		w.exec(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status) VALUES($1,$2,CURRENT_DATE,'Taxi',$3::numeric,'APPROVED')`, w.company, employee, amount)
	}
	w.refresh(main)
	require.Equal(t, "2 -1200 committed, 4 -960 committed", w.lines("APPROVED_PAYROLL"))
	require.Equal(t, "0 -650 committed", w.lines("APPROVED_PAYMENT"))
	require.Equal(t, "0 -100 committed", w.lines("EXPENSE_CLAIM"))

	for _, amount := range []string{"-1200", "-310", "-600", "-50", "-100"} {
		w.stated(amount, 0)
	}
	w.refresh(main)
	require.Equal(t, "2 -1200 probable MAYBE_PAID, 4 -960 committed", w.lines("APPROVED_PAYROLL"), "one of three transfers tells nothing")
	require.Equal(t, "0 -650 probable MAYBE_PAID", w.lines("APPROVED_PAYMENT"), "a row for each payment")
	require.Equal(t, "0 -100 probable MAYBE_PAID", w.lines("EXPENSE_CLAIM"))
	require.Equal(t, "5 -1950.00", w.remark("MAYBE_PAID"), "a payroll, two payments of the batch and two claims")

	// Recorded as paid, its row explains nothing else.
	w.paid(w.id(`SELECT MIN(id) FROM payroll_runs WHERE company_id=$1`, w.company), 0)
	w.bill("1200", 5)
	w.refresh(main)
	require.Equal(t, "5 -1200 committed", w.lines("POSTED_AP"))
}

// TestABatchThatIsBookedInPart: a batch that somebody confirms is booked for one supplier after the other. When one of
// them fails, what the others got has left the bank account and is not expected again.
func TestABatchThatIsBookedInPart(t *testing.T) {
	w := newWithheld(t)
	b := w.batch("IDR")
	goods := w.bill("IDR", "500000", "0", 0)
	_, err := b.add(goods, "300000")
	require.NoError(t, err)
	w.supplier = w.id(`INSERT INTO suppliers(code,name,company_id,tax_id) VALUES('S2'||$1,'Second',$2,'0123456789012345') RETURNING id`, w.suffix, w.company)
	b.theirs = w.id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,currency,effective_from,verification_status,hold_payments,created_by,approved_by) VALUES($1,$2,'x','3','IDR','2020-01-01','VERIFIED',FALSE,$3,$3) RETURNING id`, w.company, w.supplier, w.user)
	services := w.bill("IDR", "1000000", "0", w.kind)
	_, err = b.add(services, "980000")
	require.NoError(t, err)
	w.exec(`UPDATE treasury_payment_batches SET status='EXPORTED',exported_at=NOW() WHERE id=$1`, b.id)
	toGo := func() (batch, invoices float64) {
		today := shared.BusinessToday()
		reading, err := forecasting.NewBooks(w.pool).Read(t.Context(), w.company, 0, today, today.AddDate(0, 3, 0))
		require.NoError(t, err)
		for _, flow := range reading.Flows {
			amount := fx.MustDecimal(flow.Amount.Amount.String()).Float64()
			switch flow.SourceType {
			case forecasting.SourceTypeApprovedPayment:
				batch += amount
			case forecasting.SourceTypePostedAP:
				invoices += amount
			}
		}
		return batch, invoices
	}
	batch, invoices := toGo()
	require.EqualValues(t, []float64{-1280000, -200000}, []float64{batch, invoices})

	w.exec(`UPDATE suppliers SET tax_id='' WHERE id=$1`, w.supplier)
	answer := w.clerk.sendAs("application/json", http.MethodPost, fmt.Sprintf("/finance/treasury/batches/%d/settle", b.id), `{}`)
	require.Equal(t, http.StatusBadRequest, answer.Code)
	require.Equal(t, "EXPORTED POSTED 300000.00 0.00 POSTED -", w.text(`SELECT status FROM treasury_payment_batches WHERE id=$1`, b.id)+" "+w.state(goods)+" "+w.state(services))
	batch, invoices = toGo()
	require.EqualValues(t, []float64{-980000, -200000}, []float64{batch, invoices})
}

// TestNothingIsLeftOutInSilence: what does not count is mentioned.
func TestNothingIsLeftOutInSilence(t *testing.T) {
	w := newForecastSuite(t, "full")
	w.rules(map[string]string{"forecast": "on", "withheld_tax_due_day": "20", "contributions_due_day": "5"})
	main := w.scenario()

	t.Run("the orders of customers", func(t *testing.T) {
		// Orders whose money should have come long ago. They leave the unused money of the customer to others.
		for _, day := range []int{-200, 3} {
			order := w.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,expected_delivery_date,status,total_amount,created_by) VALUES('SO'||$4::int||$1::text,$2,$3,CURRENT_DATE-300,CURRENT_DATE+$4::int,'CONFIRMED',500,$5) RETURNING id`, w.suffix, w.company, w.customer, day, w.user)
			w.exec(`UPDATE sales_orders SET total_amount=500 WHERE id=$1`, order)
		}
		w.exec(`UPDATE customers SET payment_terms_days=0 WHERE id=$1`, w.customer)
		w.refresh(main)
		require.Equal(t, "3 500 probable", w.lines("SALES_ORDER"))
		require.Equal(t, "1 500.00", w.remark("ORDER_LATE"))
		settled := w.invoice("1", 1)
		w.exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,currency,on_account,bank_account_id) VALUES('FP'||$1,$2,201,NOW()-INTERVAL '40 days','IDR',TRUE,$3)`, w.suffix, settled, w.bank)
		w.refresh(main)
		require.Equal(t, "3 300 probable CREDIT", w.lines("SALES_ORDER"))
	})

	t.Run("invoices in draft", func(t *testing.T) {
		// An invoice in draft: an open order counts in its place, a closed one does not.
		product := w.product(w.company, "Cable")
		order := w.id(`INSERT INTO pos(number,supplier_id,status,currency,expected_date,company_id) VALUES('PO'||$1,$2,'APPROVED','IDR',CURRENT_DATE+6,$3) RETURNING id`, w.suffix, w.supplier, w.company)
		w.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,1,800)`, order, product)
		bill := w.bill("800", 9)
		w.exec(`UPDATE ap_invoices SET status='DRAFT',po_id=$2 WHERE id=$1`, bill, order)
		w.refresh(main)
		require.Equal(t, "6 -800 probable", w.lines("APPROVED_PO"))
		require.Empty(t, w.lines("POSTED_AP"))
		w.exec(`UPDATE pos SET status='CLOSED' WHERE id=$1`, order)
		w.refresh(main)
		require.Empty(t, w.lines("APPROVED_PO"))
		require.Equal(t, "9 -800 probable DRAFT", w.lines("POSTED_AP"))
		w.exec(`UPDATE ap_invoices SET due_at=CURRENT_DATE-32 WHERE id=$1`, bill)
		w.refresh(main)
		require.Empty(t, w.lines("POSTED_AP"))
		require.Equal(t, "1 -800.00", w.remark("DRAFT_OLD"))
	})

	t.Run("a payroll that waits for its approval", func(t *testing.T) {
		// The tax and the contributions of a payroll that waits for its approval are as probable as the payroll.
		run := w.draftPayroll(1, 920)
		w.exec(`UPDATE payroll_run_lines SET pph21=50,employee_bpjs=30,employer_bpjs=70 WHERE run_id=$1`, run)
		w.exec(`UPDATE payroll_runs SET status='APPROVAL' WHERE id=$1`, run)
		w.refresh(main)
		pay := shared.BusinessToday().AddDate(0, 0, 1)
		first := pay.AddDate(0, 0, 1-pay.Day()).AddDate(0, 1, 0)
		inDays := func(day int) int { return int(first.AddDate(0, 0, day-1).Sub(shared.BusinessToday()).Hours() / 24) }
		require.Equal(t, fmt.Sprintf("%d -100 probable DRAFT, %d -50 probable DRAFT", inDays(5), inDays(20)), w.lines("TAX_OBLIGATION"))
	})
}
