//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestExpenseClaimsArePostedAndPaid follows claims from the portal to the bank account.
func TestExpenseClaimsArePostedAndPaid(t *testing.T) {
	f := newApprovalSuite(t, "full")
	today := shared.BusinessToday().Format("2006-01-02")
	account := func(code, kind string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,$2::account_type,$3) RETURNING id`, code+f.suffix[len(f.suffix)-9:], kind, f.company)
	}
	travel, meals, owed, cash := account("TRV", "EXPENSE"), account("MEA", "EXPENSE"), account("EMP", "LIABILITY"), account("BNK", "ASSET")
	bank := f.id(`INSERT INTO bank_accounts(company_id,gl_account_id,name,account_number,currency) VALUES($1,$2,'BCA',$3,'IDR') RETURNING id`, f.company, cash, f.suffix)
	chief, worker := f.user("chief", f.company, "approvals.inbox"), f.user("worker", f.company)
	cashier := f.user("cashier", f.company, "hr.expense.pay")
	f.user("clerk", f.company, "hr.expense.admin")
	elsewhere, _, _ := f.httpSuite.company("Z")
	f.user("stranger", elsewhere, "hr.expense.pay")
	hire := func(name string, user int64, manager any) int64 {
		id := f.employee(f.company, name)
		f.exec(`UPDATE hr_employees SET user_id=$1,manager_id=$2 WHERE id=$3`, user, manager, id)
		return id
	}
	head := hire("Chief", chief, nil)
	workerRecord := hire("Worker", worker, head)
	cashierRecord := hire("Cashier", cashier, head)
	f.exec(`INSERT INTO approval_policies(name,module,company_id,created_by) VALUES('claims','EXPENSE',$1,$2)`, f.company, chief)
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) SELECT id,1,'one',$2 FROM approval_policies WHERE company_id=$1 AND module='EXPENSE'`, f.company, chief)
	boss, me, pay, clerk, stranger := f.signIn("chief"), f.signIn("worker"), f.signIn("cashier"), f.signIn("clerk"), f.signIn("stranger")

	const page = "/hr/expenses/payments"
	claim := func(c *sweepClient, category, amount string) (int, int64) {
		w := c.sendJSON(http.MethodPost, "/portal/employee/expenses", fmt.Sprintf(`{"claim_date":%q,"category":%q,"description":"x","amount":%q}`, today, category, amount))
		return w.Code, f.id(`SELECT COALESCE(MAX(id),0) FROM hr_expense_claims WHERE company_id=$1`, f.company)
	}
	approve := func(id int64) {
		t.Helper()
		boss.do(http.MethodPost, fmt.Sprintf("/approvals/%d/approve", f.id(`SELECT approval_request_id FROM hr_expense_claims WHERE id=$1`, id)), nil, nil)
		require.Equal(t, "APPROVED", f.text(`SELECT status FROM hr_expense_claims WHERE id=$1`, id))
	}
	posted := func(id int64) bool {
		return f.id(`SELECT (posted_on IS NOT NULL)::int FROM hr_expense_claims WHERE id=$1`, id) == 1
	}
	balance := func(account int64) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id AND e.status='POSTED' AND e.company_id=$1 WHERE l.account_id=$2`, f.company, account)
	}
	tell := func(c *sweepClient, path string, form url.Values, want string) {
		t.Helper()
		_, said := c.tell(path, form)
		require.Contains(t, said, want)
	}

	// Before the company names an account, a claim is approved and waits.
	code, early := claim(me, "Taksi", "125000.50")
	require.Equal(t, http.StatusOK, code)
	approve(early)
	require.False(t, posted(early))
	require.Equal(t, http.StatusForbidden, clerk.do(http.MethodGet, page, nil, nil).Code)
	require.NotContains(t, stranger.do(http.MethodGet, page, nil, nil).Body.String(), "Taksi")
	at := fmt.Sprintf("/hr/expenses/%d", early)
	tell(pay, at+"/post", url.Values{"account_id": {fmt.Sprint(travel)}, "day": {today}}, "First choose the account")
	tell(pay, "/hr/expenses/settings", url.Values{"payable_account_id": {fmt.Sprint(travel)}}, "Choose an active account of this company")
	tell(pay, "/hr/expenses/settings", url.Values{"payable_account_id": {fmt.Sprint(owed)}}, "The settings were saved")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, at+"/post", url.Values{"account_id": {fmt.Sprint(travel)}, "day": {today}}, nil).Code)
	tell(pay, at+"/post", url.Values{"account_id": {"0"}, "day": {today}}, "Choose an active account of this company")
	tell(pay, at+"/post", url.Values{"account_id": {fmt.Sprint(travel)}, "day": {"2099-01-01"}}, "today at the latest")
	tell(pay, at+"/post", url.Values{"account_id": {fmt.Sprint(travel)}, "day": {today}}, "The claim was posted")
	tell(pay, at+"/post", url.Values{"account_id": {fmt.Sprint(travel)}, "day": {today}}, "The state of this claim has changed")
	require.Equal(t, "125000.50", balance(travel))
	require.Equal(t, "-125000.50", balance(owed))

	// With categories employees choose from them, and a claim is posted with its approval.
	tell(pay, "/hr/expenses/categories", url.Values{"name": {"Makan"}, "account_id": {fmt.Sprint(meals)}}, "The category was saved")
	require.Contains(t, me.do(http.MethodGet, "/portal/employee/expenses", nil, nil).Body.String(), `"categories":["Makan"]`)
	code, _ = claim(me, "Taksi", "5")
	require.Equal(t, http.StatusBadRequest, code)
	_, lunch := claim(me, "makan", "80000")
	approve(lunch)
	require.True(t, posted(lunch))
	require.Equal(t, "80000.00", balance(meals))

	// Nobody pays their own, and a claim is paid once.
	_, own := claim(pay, "Makan", "1000")
	approve(own)
	payment := func(ids ...int64) url.Values {
		form := url.Values{"bank_account_id": {fmt.Sprint(bank)}, "day": {today}}
		for _, id := range ids {
			form.Add("claim", fmt.Sprint(id))
		}
		return form
	}
	tell(pay, page, payment(lunch, own), "Somebody else has to post and pay your own claim")
	f.exec(`UPDATE hr_expense_claims SET posted_on=CURRENT_DATE,payable_account_id=$2 WHERE id=$1`, own, owed)
	f.exec(`UPDATE hr_employees SET user_id=NULL WHERE id=$1`, cashierRecord)
	tell(pay, page, payment(own), "Somebody else has to post and pay your own claim")
	f.exec(`UPDATE hr_employees SET user_id=$2 WHERE id=$1`, cashierRecord, cashier)
	f.exec(`UPDATE hr_expense_claims SET posted_on=NULL,payable_account_id=NULL WHERE id=$1 AND posting=0`, own)
	tell(pay, page, payment(), "Choose the claims")
	stranger.do(http.MethodPost, page, payment(lunch), nil)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM expense_payments p JOIN bank_accounts b ON b.id=p.bank_account_id WHERE b.id=$1`, bank))
	f.atOnce("cashier", page, payment(early, lunch))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM expense_payments WHERE company_id=$1`, f.company), "of two requests at once")
	pay = f.signIn("cashier")
	require.Equal(t, "-205000.50", balance(cash))
	require.Equal(t, "-1000.00", balance(owed), "what is owed to the cashier")
	require.Contains(t, me.do(http.MethodGet, "/portal/employee/expenses", nil, nil).Body.String(), `"status":"PAID"`)
	tell(pay, at+"/withdraw", url.Values{"reason": {"x"}}, "The state of this claim has changed")

	// Taken back: the payment, then a claim.
	undo := fmt.Sprintf("%s/%d/undo", page, f.id(`SELECT id FROM expense_payments WHERE company_id=$1 AND undone_at IS NULL`, f.company))
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, undo, url.Values{"reason": {"x"}}, nil).Code)
	tell(pay, undo, url.Values{"reason": {" "}}, "Say why")
	tell(pay, undo, url.Values{"reason": {"wrong account"}}, "The payment was undone")
	tell(pay, undo, url.Values{"reason": {"again"}}, "The state of this claim has changed")
	require.Equal(t, "0.00", balance(cash))
	require.Equal(t, "-206000.50", balance(owed))
	tell(pay, at+"/withdraw", url.Values{"reason": {"claimed twice"}}, "The claim was withdrawn")
	require.Equal(t, "CANCELLED", f.text(`SELECT status FROM hr_expense_claims WHERE id=$1`, early))
	require.Equal(t, "0.00", balance(travel))
	require.Equal(t, "-81000.00", balance(owed))

	// A closed month does not stop the decision.
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'HARD_CLOSED' FROM periods WHERE $2::date BETWEEN start_date AND end_date`, f.company, today)
	_, late := claim(me, "Makan", "7")
	approve(late)
	require.False(t, posted(late))
	tell(pay, fmt.Sprintf("/hr/expenses/%d/post", late), url.Values{"account_id": {fmt.Sprint(meals)}, "day": {today}}, "No accounting period is open for")

	// Claims from before: those that were paid another way get no entry, and do not hide the others.
	f.exec(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status,decided_at) SELECT $1,$2,'2020-01-05','Lama',10,'APPROVED','2020-01-06' FROM generate_series(1,60)`, f.company, workerRecord)
	require.Contains(t, pay.do(http.MethodGet, page, nil, nil).Body.String(), "50 of 61 shown")
	old := f.id(`SELECT MIN(id) FROM hr_expense_claims WHERE company_id=$1 AND category='Lama'`, f.company)
	before := f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, f.company)
	tell(pay, "/hr/expenses/settle", url.Values{"claim": {fmt.Sprint(old)}}, "Say why")
	tell(pay, "/hr/expenses/settle", url.Values{"reason": {"cash"}}, "Choose the claims")
	stranger.do(http.MethodPost, "/hr/expenses/settle", url.Values{"claim": {fmt.Sprint(old)}, "until": {today}, "reason": {"cash"}}, nil)
	settled := func() int64 {
		return f.id(`SELECT COUNT(*) FROM hr_expense_claims WHERE company_id=$1 AND settled_at IS NOT NULL`, f.company)
	}
	require.Zero(t, settled())
	tell(pay, "/hr/expenses/settle", url.Values{"until": {"2099-12-31"}, "reason": {"cash"}}, "today at the latest")
	tell(pay, "/hr/expenses/settle", url.Values{"until": {today}, "claim": {fmt.Sprint(old)}, "reason": {"cash"}}, "not both")
	mine := f.id(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,amount,status,decided_at) VALUES($1,$2,'2020-01-05','Sendiri',10,'APPROVED','2020-01-06') RETURNING id`, f.company, cashierRecord)
	tell(pay, "/hr/expenses/settle", url.Values{"claim": {fmt.Sprint(mine)}, "reason": {"cash"}}, "Somebody else has to post and pay your own claim")
	tell(pay, "/hr/expenses/settle", url.Values{"claim": {fmt.Sprint(old)}, "reason": {"cash"}}, "1 claims, Rp 10.00, were marked as paid")
	require.EqualValues(t, 1, settled())
	tell(pay, fmt.Sprintf("/hr/expenses/%d/post", old), url.Values{"account_id": {fmt.Sprint(meals)}, "day": {today}}, "The state of this claim has changed")
	tell(pay, "/hr/expenses/settle", url.Values{"until": {"2020-01-06"}, "reason": {"with the salary"}}, "marked as paid")
	require.EqualValues(t, 60, settled(), "without one's own")
	key := regexp.MustCompile(`name="at" value="([^"]+)"`).FindStringSubmatch(pay.do(http.MethodGet, page, nil, nil).Body.String())
	require.NotNil(t, key)
	stranger.do(http.MethodPost, "/hr/expenses/settle/undo", url.Values{"at": {key[1]}, "reason": {"x"}}, nil)
	require.EqualValues(t, 60, settled())
	tell(pay, "/hr/expenses/settle/undo", url.Values{"at": {key[1]}, "reason": {"too many"}}, "The claims are open again")
	require.EqualValues(t, 1, settled())
	tell(pay, "/hr/expenses/settle", url.Values{"until": {"2020-01-06"}, "reason": {"with the salary"}}, "59 claims")
	require.Equal(t, before, f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, f.company))
	require.Contains(t, me.do(http.MethodGet, "/portal/employee/expenses", nil, nil).Body.String(), `"category":"Lama","description":"","amount":"10.00","currency":"IDR","document_id":null,"status":"PAID"`)

	// A category whose account is gone can be hidden, and rupiah is not written into books in dollars.
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, meals)
	tell(pay, "/hr/expenses/categories", url.Values{"name": {"Makan"}, "account_id": {fmt.Sprint(meals)}, "active": {"false"}}, "The category was saved")
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, owed)
	require.Contains(t, pay.do(http.MethodGet, page, nil, nil).Body.String(), "Nothing is posted before that")
	f.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, owed)
	f.exec(`UPDATE companies SET base_currency='USD' WHERE id=$1`, f.company)
	tell(pay, "/hr/expenses/settings", url.Values{"payable_account_id": {fmt.Sprint(owed)}}, "books kept in rupiah")
	tell(pay, fmt.Sprintf("/hr/expenses/%d/post", late), url.Values{"account_id": {fmt.Sprint(travel)}, "day": {today}}, "books kept in rupiah")

	require.Zero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='EXPENSE_SETTINGS' AND entity='hr_expense_claim' AND company_id=$1`, f.company), "settings are not the history of a claim")
	for _, action := range []string{"EXPENSE_SETTLED", "EXPENSE_SETTLEMENT_UNDONE", "EXPENSE_POSTED", "EXPENSE_PAID", "EXPENSE_PAYMENT_UNDONE", "EXPENSE_WITHDRAWN", "EXPENSE_SETTINGS"} {
		require.NotZero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action=$1 AND company_id=$2 AND actor_id=$3`, action, f.company, cashier), action)
	}
}
