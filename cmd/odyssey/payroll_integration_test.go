//go:build integration

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// payrollSuite is a company that has never paid anybody, with somebody who may do everything and
// somebody who approves.
type payrollSuite struct {
	*approvalSuite
	c, boss  *sweepClient
	accounts map[string]int64
	pay      time.Time // the pay day, the last of this month
}

func newPayrollSuite(t *testing.T) *payrollSuite {
	f := &payrollSuite{approvalSuite: newApprovalSuite(t, "full"), accounts: map[string]int64{}}
	_, f.c = f.everything("paymaster", f.company)
	boss := f.user("boss", f.company, "approvals.inbox")
	f.boss = f.signIn("boss")
	f.exec(`INSERT INTO approval_policies(name,module,company_id,created_by) VALUES('pay','PAYROLL',$1,$2)`, f.company, f.buyer)
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) SELECT id,1,'one',$2 FROM approval_policies WHERE company_id=$1 AND module='PAYROLL'`, f.company, boss)
	for name, kind := range map[string]string{"SALARY": "EXPENSE", "EMPLOYER": "EXPENSE", "PAYABLE": "LIABILITY", "PPH21": "LIABILITY", "BPJS": "LIABILITY", "COOP": "LIABILITY"} {
		f.accounts[name] = f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,$2::account_type,$3) RETURNING id`, name+f.suffix[len(f.suffix)-9:], kind, f.company)
	}
	today := shared.BusinessToday()
	f.pay = time.Date(today.Year(), today.Month()+1, 0, 0, 0, 0, 0, time.UTC)
	return f
}

// employee hires somebody with a salary since the first of last year.
func (f *payrollSuite) employee(number, name string, hired time.Time, salary int64) int64 {
	id := f.id(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) VALUES($1,$2,$3,$4,$5) RETURNING id`, f.company, number, name, f.email(strings.ToLower(number)), hired)
	if salary > 0 {
		f.exec(`INSERT INTO payroll_compensation_assignments(employee_id,base_salary,ptkp_code,bank_code,bank_account_number,bank_account_name,effective_from) VALUES($1,$2,'TK/0','BCA','123'||$1::bigint,$3,$4)`, id, salary, name, hired)
	}
	return id
}

func (f *payrollSuite) press(path string, form url.Values) string {
	f.t.Helper()
	code, page := f.c.tell(path, form)
	require.Equal(f.t, http.StatusSeeOther, code, page)
	return page
}

func (f *payrollSuite) refused(path string, form url.Values, why string) {
	f.t.Helper()
	w := f.c.do(http.MethodPost, path, form, nil)
	require.Equal(f.t, http.StatusBadRequest, w.Code)
	require.Contains(f.t, w.Body.String(), why)
}

// setUp fills in the settings with the forms of the page.
func (f *payrollSuite) setUp() {
	f.t.Helper()
	f.press("/payroll/settings/policies", url.Values{"policy_from": {f.pay.AddDate(-1, 0, 0).Format("2006-01") + "-01"}, "divisor": {"173"}, "first_hour": {"1.5"}, "later_hours": {"2"}, "risk_class": {"LOW"}, "rounding": {"1"}})
	f.press("/payroll/settings/accounts", url.Values{"salary_account_id": {fmt.Sprint(f.accounts["SALARY"])}, "employer_bpjs_account_id": {fmt.Sprint(f.accounts["EMPLOYER"])}, "payable_account_id": {fmt.Sprint(f.accounts["PAYABLE"])}, "pph21_account_id": {fmt.Sprint(f.accounts["PPH21"])}, "bpjs_account_id": {fmt.Sprint(f.accounts["BPJS"])}})
	first := f.pay.Format("2006-01") + "-01"
	f.press("/payroll/settings/periods", url.Values{"period_code": {f.pay.Format("2006-01")}, "starts_on": {first}, "ends_on": {f.pay.Format(time.DateOnly)}, "pay_date": {f.pay.Format(time.DateOnly)}})
}

func (f *payrollSuite) components() (meal, loan int64) {
	f.press("/payroll/settings/components", url.Values{"code": {"meal"}, "name": {"Uang makan"}, "kind": {"EARNING"}})
	f.press("/payroll/settings/components", url.Values{"code": {"COOP"}, "name": {"Koperasi"}, "kind": {"DEDUCTION"}, "account_id": {fmt.Sprint(f.accounts["COOP"])}})
	component := func(code string) int64 {
		return f.id(`SELECT id FROM payroll_components WHERE company_id=$1 AND code=$2`, f.company, code)
	}
	return component("MEAL"), component("COOP")
}

func (f *payrollSuite) run() (id int64, path string) {
	id = f.id(`SELECT MAX(id) FROM payroll_runs WHERE company_id=$1`, f.company)
	return id, fmt.Sprintf("/payroll/%d", id)
}

func (f *payrollSuite) pays(run int64, number string) string {
	return f.text(`SELECT CONCAT_WS(' ',l.base_salary::bigint,l.allowances::bigint,l.overtime::bigint,l.thr::bigint,l.gross::bigint,l.employee_bpjs::bigint,l.pph21::bigint,l.other_deductions::bigint,l.net_pay::bigint) FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number=$2`, run, number)
}

// TestPayrollFromNothing sets payroll up on its pages, pays people, and follows the money to the
// ledger, the file for the bank and the payslips.
func TestPayrollFromNothing(t *testing.T) {
	printer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("%PDF-1.7 " + strings.Repeat("x", 2048)))
	}))
	t.Cleanup(printer.Close)
	t.Setenv("GOTENBERG_URL", printer.URL)
	f := newPayrollSuite(t)
	list := func() string { return f.c.do(http.MethodGet, "/payroll", nil, nil).Body.String() }
	require.Contains(t, list(), "are still missing")

	// Mistakes in the settings are explained and store nothing.
	policy := url.Values{"policy_from": {"2026-01-01"}, "divisor": {"173"}, "first_hour": {"1.5"}, "later_hours": {"20"}, "risk_class": {"LOW"}, "rounding": {"1"}}
	f.refused("/payroll/settings/policies", policy, "at most 10")
	policy.Set("later_hours", "2")
	policy.Set("risk_class", "NONE")
	f.refused("/payroll/settings/policies", policy, "Choose the JKK risk class")
	f.refused("/payroll/settings/accounts", url.Values{"salary_account_id": {fmt.Sprint(f.accounts["PAYABLE"])}}, "Choose a fitting account for")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM payroll_account_mappings WHERE company_id=$1`, f.company))
	f.setUp()
	require.NotContains(t, list(), "are still missing")
	f.refused("/payroll/settings/periods", url.Values{"period_code": {"X"}, "starts_on": {f.pay.Format(time.DateOnly)}, "ends_on": {f.pay.Format(time.DateOnly)}, "pay_date": {f.pay.Format(time.DateOnly)}}, "This period overlaps another one")
	settings := f.c.do(http.MethodGet, "/payroll/settings", nil, nil).Body.String()
	require.Contains(t, settings, `value="`+f.pay.AddDate(0, 0, 1).Format("2006-01")+`"`, "the next month is proposed")
	meal, coop := f.components()

	// Ayu has been there for years, Budi for four months, Citra begins next month, Dewi has no
	// salary yet, and Eko has no bank account.
	long := f.pay.AddDate(-3, 0, 0)
	ayu := f.employee("E1", "Ayu", long, 8_000_000)
	f.employee("E2", "Budi", f.pay.AddDate(0, 0, 1).AddDate(0, -5, 0), 6_000_000)
	f.employee("E3", "Citra", f.pay.AddDate(0, 0, 1), 5_000_000)
	f.employee("E4", "Dewi", long, 0)
	eko := f.employee("E5", "Eko", long, 5_000_000)
	f.exec(`UPDATE payroll_compensation_assignments SET bank_code='',bank_account_number='' WHERE employee_id=$1`, eko)

	// Ayu gets a meal allowance every month and pays the cooperative.
	from := f.pay.Format("2006-01") + "-01"
	f.press("/payroll/recurring", url.Values{"employee": {"e1"}, "component_id": {fmt.Sprint(meal)}, "amount": {"500000"}, "from": {from}})
	f.refused("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(meal)}, "amount": {"500000"}, "from": {from}}, "has that component then already")
	f.press("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(coop)}, "amount": {"100000"}, "from": {from}})
	f.refused("/payroll/recurring", url.Values{"employee": {"E4"}, "component_id": {fmt.Sprint(coop)}, "amount": {"100000"}, "from": {from}}, "has no salary since that day")

	period := f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)
	require.Contains(t, f.press("/payroll", url.Values{"period_id": {fmt.Sprint(period)}}), "was created and calculated")
	run, path := f.run()
	page := func() string { return f.c.do(http.MethodGet, path, nil, nil).Body.String() }
	require.Regexp(t, `(?s)Not paid, because they have no salary.*Dewi.*Without a bank account.*Eko`, page())
	require.NotContains(t, page(), "Citra")
	// BPJS of the employee: 1% health, 2% JHT, 1% JP. The meal allowance is not taxed: 8,000,000 with
	// 4% + 0.54% + 0.3% from the employer is 8,387,200 at 1.5%.
	require.Equal(t, "8000000 500000 0 0 8500000 320000 125808 100000 7954192", f.pays(run, "E1"))
	require.Empty(t, f.text(`SELECT COALESCE(MAX(e.name),'') FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number IN ('E3','E4')`, run))

	// Two evenings of overtime have two first hours.
	for day, minutes := range map[int]int{-10: 60, -9: 120} {
		f.exec(`INSERT INTO hr_overtime_requests(company_id,employee_id,worked_on,minutes,status,decided_at) VALUES($1,$2,$3,$4,'APPROVED',NOW())`, f.company, ayu, f.pay.AddDate(0, 0, day), minutes)
	}
	f.press(path+"/calculate", nil)
	// 8,000,000 / 173 = 46,242.77 an hour: 1.5 + 1.5 + 2.
	require.Contains(t, f.pays(run, "E1"), "8000000 500000 231214 0 ")

	// One-offs and the holiday allowance.
	one := url.Values{"employee": {"E2 · Budi"}, "component_id": {fmt.Sprint(coop)}, "amount": {"9.000.000"}, "reason": {"pinjaman"}}
	f.refused(path+"/adjustments", one, "Enter a plain number")
	one.Set("amount", "9000000")
	f.press(path+"/adjustments", one)
	f.refused(path+"/adjustments", one, "exactly like it already")
	f.refused(path+"/calculate", nil, "Cannot be calculated: Budi (the deductions exceed the pay)")
	f.press(fmt.Sprintf("%s/adjustments/%d/remove", path, f.id(`SELECT MAX(id) FROM payroll_adjustments WHERE period_id=$1`, period)), nil)
	f.press(path+"/thr/propose", url.Values{"holiday": {f.pay.Format(time.DateOnly)}})
	require.Equal(t, "Ayu 8000000, Budi 2000000, Eko 5000000", f.text(`SELECT STRING_AGG(e.name||' '||t.amount::bigint,', ' ORDER BY e.name) FROM payroll_thr t JOIN hr_employees e ON e.id=t.employee_id WHERE t.period_id=$1`, period), "four months are four twelfths")
	f.refused(path+"/thr/propose", url.Values{"holiday": {f.pay.Format(time.DateOnly)}}, "Nobody else is entitled to one")
	f.press(path+"/thr", url.Values{"thr_employee": {"E5"}, "thr_amount": {"0"}})

	// Whoever submits sees the figures first.
	f.refused(path+"/submit", nil, "were calculated again and have changed")
	require.Contains(t, f.pays(run, "E2"), "6000000 0 0 2000000 8000000 ")
	f.press(path+"/submit", nil)
	f.refused(path+"/adjustments", one, "was submitted already")
	f.refused(path+"/calculate", nil, "Not possible in this status")
	request := f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run)

	// It cannot be posted while the accounting period is closed, but later.
	books := f.id(`SELECT id FROM periods WHERE $1::date BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1`, f.pay)
	f.exec(`UPDATE periods SET status='LOCKED' WHERE id=$1`, books)
	require.Contains(t, f.decide(f.boss, request, "approve"), "applying the result failed")
	require.Contains(t, page(), "Approved, but it could not be posted yet")
	f.refused(path+"/post", nil, "No accounting period is open for this pay day")
	f.exec(`UPDATE periods SET status='OPEN' WHERE id=$1`, books)
	require.Contains(t, f.press(path+"/post", nil), "The payroll was posted")

	// The journal says what is owed to whom.
	posted := func(account string) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2`, f.company, f.accounts[account])
	}
	sum := func(columns string) string {
		return f.text(`SELECT SUM(`+columns+`)::bigint::text FROM payroll_run_lines WHERE run_id=$1`, run)
	}
	require.Equal(t, sum("gross"), posted("SALARY"))
	require.Equal(t, sum("-net_pay"), posted("PAYABLE"), "what the bank pays")
	require.Equal(t, "-100000", posted("COOP"))
	require.Equal(t, sum("-pph21"), posted("PPH21"))
	require.Equal(t, sum("-employee_bpjs-employer_bpjs"), posted("BPJS"))
	require.Equal(t, "POSTED CLOSED", f.text(`SELECT r.status||' '||p.status FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.id=$1`, run))

	// The bank gets a file without the one who has no account; everybody has a payslip.
	csv := f.c.do(http.MethodGet, path+"/bank.csv", nil, nil).Body.String()
	require.Equal(t, 3, strings.Count(csv, "\n"), csv)
	require.NotContains(t, csv, "Eko")
	slips := regexp.MustCompile(`/payroll/payslips/\d+\.pdf`).FindAllString(page(), -1)
	require.Len(t, slips, 3)
	require.Equal(t, http.StatusOK, f.c.do(http.MethodGet, slips[0], nil, nil).Code)

	// Overtime that is approved now is not lost unseen.
	f.exec(`INSERT INTO hr_overtime_requests(company_id,employee_id,worked_on,minutes,status,decided_at) VALUES($1,$2,$3,45,'APPROVED',NOW())`, f.company, ayu, f.pay.AddDate(0, 0, -3))
	next := f.pay.AddDate(0, 0, 1)
	last := next.AddDate(0, 1, -1)
	f.press("/payroll/settings/periods", url.Values{"period_code": {next.Format("2006-01")}, "starts_on": {next.Format(time.DateOnly)}, "ends_on": {last.Format(time.DateOnly)}, "pay_date": {last.Format(time.DateOnly)}})
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT MAX(id) FROM payroll_periods WHERE company_id=$1`, f.company))}})
	_, path = f.run()
	require.Regexp(t, `(?s)Overtime approved after the payroll.*Ayu · [0-9-]+ · 45 min`, page())
	f.press(path+"/discard", nil)
	require.Equal(t, http.StatusNotFound, f.c.do(http.MethodGet, path, nil, nil).Code)
}

// TestPayrollIsPostedAsAWhole: a release before posted the journal first and could stop there. Such
// a run is finished with that journal, unless it says something else.
func TestPayrollIsPostedAsAWhole(t *testing.T) {
	f := newPayrollSuite(t)
	f.setUp()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	run, path := f.run()
	f.press(path+"/submit", nil)
	entry := f.id(`WITH e AS (INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) SELECT p.id,r.pay_date,'PAYROLL',x.run_uuid,'half',$2 FROM payroll_runs x JOIN payroll_periods r ON r.id=x.period_id JOIN periods p ON r.pay_date BETWEEN p.start_date AND p.end_date WHERE x.id=$1 ORDER BY p.id DESC LIMIT 1 RETURNING id,source_id),
		k AS (INSERT INTO source_links(module,ref_id,je_id) SELECT 'PAYROLL',source_id,id FROM e)
		SELECT id FROM e`, run, f.company)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,1000,0),($1,$3,0,1000)`, entry, f.accounts["SALARY"], f.accounts["PAYABLE"])
	request := f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run)
	require.Contains(t, f.decide(f.boss, request, "approve"), "applying the result failed")
	f.refused(path+"/post", nil, "exists with another amount")
	f.exec(`UPDATE journal_lines SET debit=(debit>0)::int*t.amount,credit=(credit>0)::int*t.amount FROM (SELECT SUM(gross+employer_bpjs) AS amount FROM payroll_run_lines WHERE run_id=$2) t WHERE je_id=$1`, entry, run)
	f.press(path+"/post", nil)
	require.EqualValues(t, entry, f.id(`SELECT journal_entry_id FROM payroll_runs WHERE id=$1`, run))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM payroll_payslips s JOIN payroll_run_lines l ON l.id=s.run_line_id WHERE l.run_id=$1`, run))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1 AND source_module='PAYROLL'`, f.company))
}

// TestPayrollIsForThoseWhoMay: pay is seen and changed only with the permissions for it, and only in
// the own company.
func TestPayrollIsForThoseWhoMay(t *testing.T) {
	f := newPayrollSuite(t)
	f.setUp()
	meal, _ := f.components()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	_, path := f.run()
	f.press("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(meal)}, "amount": {"500000"}, "from": {"2026-01-01"}})
	recurring := f.id(`SELECT MAX(id) FROM payroll_recurring_components WHERE component_id=$1`, meal)

	f.user("reader", f.company, "payroll.view")
	f.user("clerk", f.company, "payroll.view", "payroll.process")
	other, _, _ := f.httpSuite.company("P")
	_, stranger := f.everything("stranger", other)
	one := url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(meal)}, "amount": {"1"}, "reason": {"x"}}
	for name, who := range map[string]struct {
		c                         *sweepClient
		see, change, set, foreign int
	}{
		"may look":        {f.signIn("reader"), http.StatusOK, http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
		"may process":     {f.signIn("clerk"), http.StatusOK, http.StatusSeeOther, http.StatusForbidden, http.StatusSeeOther},
		"another company": {stranger, http.StatusNotFound, http.StatusNotFound, http.StatusOK, http.StatusNotFound},
	} {
		require.Equal(t, who.see, who.c.do(http.MethodGet, path, nil, nil).Code, name)
		require.Equal(t, who.change, who.c.do(http.MethodPost, path+"/adjustments", one, nil).Code, name)
		require.Equal(t, who.set, who.c.do(http.MethodGet, "/payroll/settings", nil, nil).Code, name)
		require.Equal(t, who.foreign, who.c.do(http.MethodPost, fmt.Sprintf("/payroll/recurring/%d/end", recurring), url.Values{"last_day": {f.pay.Format(time.DateOnly)}}, nil).Code, name)
	}
	require.NotContains(t, stranger.do(http.MethodGet, "/payroll/recurring", nil, nil).Body.String(), "Ayu")
	require.NotContains(t, stranger.do(http.MethodGet, "/payroll", nil, nil).Body.String(), f.pay.Format("2006-01"))
}
