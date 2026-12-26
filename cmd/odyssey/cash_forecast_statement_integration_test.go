//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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
func (w *forecastSuite) booked(amount string, day int, account int64) {
	w.stated(amount, day)
	entry := w.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,company_id) SELECT MAX(id),CURRENT_DATE,'FINANCE.BANKING','x',$1 FROM periods RETURNING id`, w.company)
	w.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,-$4::numeric,0),($1,$3,0,-$4::numeric)`, entry, account, w.ledger, amount)
	w.exec(`UPDATE bank_transactions SET status='CLEARED',gl_journal_id=$2 WHERE id=(SELECT id FROM bank_transactions WHERE bank_account_id=$1 AND import_run_id IS NOT NULL ORDER BY created_at DESC,import_run_id DESC LIMIT 1)`, w.bank, entry)
}

func (w *forecastSuite) account(name, kind string) int64 {
	return w.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3,$4) RETURNING id`, name+w.suffix[8:], name, kind, w.company)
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
	eachForecast(t, "a row that came late", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		// The row belongs to the older payment, although only the younger one can still be taken off.
		w.supplied("700", -35)
		w.supplied("700", -20)
		w.stated("-700", -19)
		opening("98600", "one row is one payment")
	})
	eachForecast(t, "one row for each employee", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		payable := w.account("PAYABLE", "LIABILITY")
		w.exec(`INSERT INTO payroll_account_mappings(company_id,mapping_type,account_id) VALUES($1,'PAYROLL_PAYABLE',$2)`, w.company, payable)
		w.paid(w.payroll(-3, 300, 300, 300), -3)
		opening("99100", "not on the statement yet")
		w.booked("-300", -3, payable)
		opening("98800", "one of three can be anything")
		w.booked("-300", -2, payable)
		opening("99100", "two of three are there, and the third is on its way")
		require.Equal(t, "0 -300 committed", w.lines("UNSEEN_PAYMENT"))
		w.booked("-300", -2, payable)
		opening("99100", "all are there")
		require.Empty(t, w.lines("UNSEEN_PAYMENT"))
		require.Empty(t, w.remark("ASSUMED"))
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
	eachForecast(t, "transfers of unknown amounts", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		w.supplied("1000", -4)
		w.stated("-250", -3)
		w.stated("-750", -3)
		opening("99000", "all that left on a day is the payment")
		w.supplied("600", -4)
		w.stated("-200", -2)
		w.stated("-10", -2)
		w.stated("-200", -2)
		w.stated("-200", -2)
		opening("98390", "three equal rows, and a fee")
	})
	eachForecast(t, "somebody knows better", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		other, _, _ := w.httpSuite.company("B")
		w.httpSuite.user("viewer", w.company, "finance.forecast.view")
		w.httpSuite.user("elsewhere", other, "finance.forecast.manage")
		viewer, elsewhere := w.signIn("viewer"), w.signIn("elsewhere")
		const page = forecastPath + "/payments"
		say := func(c *sweepClient, payment, answer string) (int, string) {
			return c.tell(page, url.Values{"payment": {payment}, "answer": {answer}})
		}

		// It left on two days in amounts that nobody has recorded.
		key := w.paid(w.payroll(-3, 900), -3)
		w.stated("-450", -3)
		w.stated("-450", -1)
		opening("98200", "the program cannot tell, and says so")
		require.Equal(t, "1 -900.00", w.remark("UNSEEN"))
		require.Contains(t, w.c.do(http.MethodGet, forecastPath, nil, nil).Body.String(), `href="`+page+`"`)
		require.Contains(t, w.c.do(http.MethodGet, page, nil, nil).Body.String(), "It is on the statement")
		require.NotContains(t, viewer.do(http.MethodGet, page, nil, nil).Body.String(), `action="`+page+`"`)
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, page, url.Values{"payment": {key}, "answer": {"yes"}}, nil).Code)
		require.Equal(t, http.StatusNotFound, elsewhere.do(http.MethodPost, page, url.Values{"payment": {key}, "answer": {"yes"}}, nil).Code)
		require.NotContains(t, elsewhere.do(http.MethodGet, page, nil, nil).Body.String(), key)
		code, said := say(w.c, key, "yes")
		require.Equal(t, http.StatusSeeOther, code)
		require.Contains(t, said, "Recorded")
		require.Contains(t, said, "treasurer")
		require.Contains(t, w.c.do(http.MethodGet, forecastPath, nil, nil).Body.String(), "or somebody said something about a payment")
		opening("99100", "it is there")
		require.Equal(t, "1 -900.00", w.remark("SAID"))
		_, said = say(w.c, key, "no")
		require.Contains(t, said, "changed since you opened")
		_, said = say(w.c, key, "undo")
		require.Contains(t, said, "Recorded")
		opening("98200", "taken back")
		_, said = say(w.c, key, "undo")
		require.Contains(t, said, "changed since you opened")
		require.Equal(t, "create yes, delete undo", w.text(`SELECT STRING_AGG(action||' '||(meta->>'answer'),', ' ORDER BY id) FROM audit_logs WHERE entity='forecast_payment_answer' AND company_id=$1`, w.company))

		// A payroll that is recorded again is another payment.
		say(w.c, key, "yes")
		w.exec(`UPDATE payroll_payments SET undone_at=NOW(),undone_by=$2,undone_reason='x' WHERE id=SPLIT_PART($1,':',2)::bigint`, key, w.user)
		w.paid(w.id(`SELECT run_id FROM payroll_payments WHERE id=SPLIT_PART($1,':',2)::bigint`, key), -3)
		opening("98200", "nobody has said anything about this one")
	})
	eachForecast(t, "a row that was booked as something else", func(t *testing.T, w *forecastSuite, opening func(string, string)) {
		key := w.supplied("5000", -2)
		w.booked("-5000", -1, w.account("RENT", "EXPENSE"))
		opening("95000", "taken for the payment")
		require.Equal(t, "1 -5000.00", w.remark("ASSUMED"))
		w.stated("-5000", 0)
		opening("90000", "a row that nobody has explained is the better one")
		require.Empty(t, w.remark("ASSUMED"))
		w.exec(`DELETE FROM bank_transactions WHERE bank_account_id=$1 AND status='PENDING'`, w.bank)
		_, said := w.c.tell(forecastPath+"/payments", url.Values{"payment": {key}, "answer": {"no"}})
		require.Contains(t, said, "Recorded")
		opening("90000", "it was the rent")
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
	require.Equal(t, "2 -1200 probable MAYBE_PAID, 4 -960 committed PARTLY_PAID", w.lines("APPROVED_PAYROLL"))
	require.Equal(t, "0 -650 probable MAYBE_PAID", w.lines("APPROVED_PAYMENT"), "a row for each payment")
	require.Equal(t, "0 -100 probable MAYBE_PAID", w.lines("EXPENSE_CLAIM"))
	require.Equal(t, "5 -1950.00", w.remark("MAYBE_PAID"), "a payroll, two payments of the batch and two claims")
	require.Contains(t, w.c.do(http.MethodGet, forecastPath+"/detail?to="+shared.BusinessToday().AddDate(0, 0, 9).Format("2006-01-02"), nil, nil).Body.String(), "May be paid in part")

	// Recorded as paid, its row explains nothing else.
	w.paid(w.id(`SELECT MIN(id) FROM payroll_runs WHERE company_id=$1`, w.company), 0)
	w.bill("1200", 5)
	w.refresh(main)
	require.Equal(t, "5 -1200 committed", w.lines("POSTED_AP"))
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
