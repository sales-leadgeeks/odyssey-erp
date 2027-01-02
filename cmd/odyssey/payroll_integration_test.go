//go:build integration

package main

import (
	"context"
	"errors"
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

	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// payrollSuite is a company that has never paid anybody, with somebody who may do everything and
// somebody who approves.
type payrollSuite struct {
	*approvalSuite
	c, boss  *sweepClient
	accounts map[string]int64
	pay      time.Time // the pay day: the last of a month that is over, and before November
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
	f.pay = time.Date(today.Year(), today.Month(), 0, 0, 0, 0, 0, time.UTC)
	if f.pay.Month() > time.October {
		f.pay = time.Date(f.pay.Year(), time.October, 31, 0, 0, 0, 0, time.UTC)
	}
	f.books(f.pay)
	return f
}

// books opens the accounting period of a month.
func (f *payrollSuite) books(day time.Time) {
	f.exec(`INSERT INTO periods(code,start_date,end_date,status) SELECT 'PAY-'||TO_CHAR($1::date,'YYYY-MM'),DATE_TRUNC('month',$1::date),DATE_TRUNC('month',$1::date)+INTERVAL '1 month'-INTERVAL '1 day','OPEN' WHERE NOT EXISTS (SELECT 1 FROM periods WHERE $1::date BETWEEN start_date AND end_date)`, day)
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
	f.press("/payroll/settings/policies", url.Values{"policy_from": {f.pay.AddDate(-1, 0, 0).Format("2006-01") + "-01"}, "divisor": {"173"}, "overtime_base": {"base"}, "first_hour": {"1.5"}, "later_hours": {"2"}, "risk_class": {"LOW"}, "rounding": {"1"}})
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

var figuresOnPage = regexp.MustCompile(`name="figures" value="([0-9a-f]*)"`)

// figures is what the page of a run says to submit.
func (f *payrollSuite) figures(path string) url.Values {
	f.t.Helper()
	found := figuresOnPage.FindStringSubmatch(f.c.do(http.MethodGet, path, nil, nil).Body.String())
	require.Len(f.t, found, 2)
	return url.Values{"figures": found[1:]}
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
	policy := url.Values{"policy_from": {"2026-01-01"}, "divisor": {"173"}, "overtime_base": {"base"}, "first_hour": {"1.5"}, "later_hours": {"20"}, "risk_class": {"LOW"}, "rounding": {"1"}}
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
	f.refused(path+"/calculate", nil, "Cannot be calculated: Budi (the deductions exceed the pay after tax)")
	f.press(fmt.Sprintf("%s/adjustments/%d/remove", path, f.id(`SELECT MAX(id) FROM payroll_adjustments WHERE period_id=$1`, period)), nil)
	f.press(path+"/thr/propose", url.Values{"holiday": {f.pay.Format(time.DateOnly)}})
	require.Equal(t, "Ayu 8000000, Budi 2000000, Eko 5000000", f.text(`SELECT STRING_AGG(e.name||' '||t.amount::bigint,', ' ORDER BY e.name) FROM payroll_thr t JOIN hr_employees e ON e.id=t.employee_id WHERE t.period_id=$1`, period), "four months are four twelfths")
	f.refused(path+"/thr/propose", url.Values{"holiday": {f.pay.Format(time.DateOnly)}}, "Nobody else is entitled to one")
	f.press(path+"/thr", url.Values{"thr_employee": {"E5"}, "thr_amount": {"0"}})

	// Nothing can be entered for somebody whom this run does not pay, and nothing is lost if
	// somebody leaves after it was.
	one.Set("employee", "E4")
	f.refused(path+"/adjustments", one, "is not paid in this period")
	f.refused(path+"/thr", url.Values{"thr_employee": {"E3"}, "thr_amount": {"100"}}, "is not paid in this period")
	f.exec(`UPDATE hr_employees SET termination_date=$2::date-60 WHERE id=$1`, eko, f.pay)
	f.exec(`INSERT INTO payroll_thr(employee_id,period_id,amount,service_months) VALUES($1,$2,1000,12)`, eko, period)
	f.refused(path+"/calculate", nil, "Eko (has a one-off or a holiday allowance but is not paid in this period; remove it first)")
	f.press(path+"/thr", url.Values{"thr_employee": {"E5"}, "thr_amount": {"0"}})
	f.exec(`UPDATE hr_employees SET termination_date=NULL WHERE id=$1`, eko)
	f.refused(path+"/thr/propose", url.Values{"holiday": {f.pay.AddDate(36, 0, 0).Format(time.DateOnly)}}, "is far from the pay day")

	// Ayu asks for overtime that nobody decides about in time.
	f.exec(`INSERT INTO approval_policies(name,module,company_id,created_by) VALUES('overtime','OVERTIME',$1,$2)`, f.company, f.buyer)
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) SELECT p.id,1,'one',u.id FROM approval_policies p,users u WHERE p.company_id=$1 AND p.module='OVERTIME' AND u.email=$2`, f.company, f.email("boss"))
	f.exec(`UPDATE hr_employees SET user_id=$2 WHERE id=$1`, ayu, f.user("ayu", f.company, "hr.overtime.request"))
	f.exec(`UPDATE hr_employees SET user_id=(SELECT id FROM users WHERE email=$2) WHERE id=$1`, eko, f.email("boss"))
	f.exec(`UPDATE hr_employees SET manager_id=$2 WHERE id=$1`, ayu, eko)
	require.Equal(t, http.StatusSeeOther, f.signIn("ayu").do(http.MethodPost, "/hr/overtime", url.Values{"worked_on": {f.pay.AddDate(0, 0, -3).Format(time.DateOnly)}, "hours": {"0.75"}, "reason": {"stok"}}, nil).Code)
	late := f.id(`SELECT COALESCE(MAX(id),0) FROM hr_overtime_requests WHERE employee_id=$1 AND status='PENDING'`, ayu)
	require.NotZero(t, late)

	// Whoever submits sees the figures first. Pressing twice does not make up for looking, and neither
	// does somebody else who calculates.
	seen := f.figures(path)
	for range 2 {
		f.refused(path+"/submit", seen, "were calculated again and have changed")
	}
	f.press(path+"/calculate", nil)
	f.refused(path+"/submit", seen, "were calculated again and have changed")
	f.refused(path+"/submit", nil, "were calculated again and have changed")
	require.Contains(t, f.pays(run, "E2"), "6000000 0 0 2000000 8000000 ")
	f.press(path+"/submit", f.figures(path))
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

	// Overtime that is decided now is refused by HR, and not lost unseen.
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM hr_overtime_requests WHERE id=$1`, late), "approve")
	require.Equal(t, "REJECTED payroll already posted", f.text(`SELECT status||' '||apply_error FROM hr_overtime_requests WHERE id=$1`, late))
	next := f.pay.AddDate(0, 0, 1)
	last := next.AddDate(0, 1, -1)
	f.press("/payroll/settings/periods", url.Values{"period_code": {next.Format("2006-01")}, "starts_on": {next.Format(time.DateOnly)}, "ends_on": {last.Format(time.DateOnly)}, "pay_date": {last.Format(time.DateOnly)}})
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT MAX(id) FROM payroll_periods WHERE company_id=$1`, f.company))}})
	_, path = f.run()
	require.Regexp(t, `(?s)Overtime decided after the payroll.*Ayu · [0-9-]+ · 45 min`, page())
	f.press(path+"/discard", nil)
	require.Equal(t, http.StatusNotFound, f.c.do(http.MethodGet, path, nil, nil).Code)

	// In the portal everybody prints their own payslip without a role, and nobody that of somebody else, not
	// even of those whom they manage.
	slip := slips[0][strings.LastIndex(slips[0], "/")+1:]
	worker := f.id(`SELECT l.employee_id FROM payroll_payslips p JOIN payroll_run_lines l ON l.id=p.run_line_id WHERE p.id=$1::bigint`, strings.TrimSuffix(slip, ".pdf"))
	chief := f.employee("M1", "Chief", f.pay.AddDate(-3, 0, 0), 0)
	for name, id := range map[string]int64{"worker": worker, "chief": chief} {
		f.exec(`UPDATE hr_employees SET user_id=$1 WHERE id=$2`, f.user(name, f.company), id)
		f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=(SELECT user_id FROM hr_employees WHERE id=$1)`, id)
	}
	f.exec(`UPDATE hr_employees SET manager_id=$1 WHERE id=$2`, chief, worker)
	mine, theirs := f.signIn("worker"), f.signIn("chief")
	require.Contains(t, mine.portal(t, "payslips"), `href="/portal/employee/payslips/`+slip+`"`)
	require.Equal(t, http.StatusOK, mine.do(http.MethodGet, "/portal/employee/payslips/"+slip, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, theirs.do(http.MethodGet, "/portal/employee/payslips/"+slip, nil, nil).Code)
	require.NotContains(t, theirs.portal(t, "payslips"), slip)
	// The older address asks for a permission, and for another one to open those of one's staff.
	lead := f.id(`SELECT user_id FROM hr_employees WHERE id=$1`, chief)
	f.works(lead, f.company, f.httpSuite.role("own-slip", "payroll.payslip.own"))
	require.Equal(t, http.StatusNotFound, f.signIn("chief").do(http.MethodGet, "/payroll/payslips/"+slip, nil, nil).Code)
	f.works(lead, f.company, f.httpSuite.role("staff-slips", "payroll.payslip.manager"))
	require.Equal(t, http.StatusOK, f.signIn("chief").do(http.MethodGet, "/payroll/payslips/"+slip, nil, nil).Code)
}

// TestPayrollIsPostedAsAWhole: a release before posted the journal first and could stop there. Such
// a run is finished with that journal, unless it says something else.
func TestPayrollIsPostedAsAWhole(t *testing.T) {
	f := newPayrollSuite(t)
	f.setUp()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	run, path := f.run()
	f.press(path+"/submit", f.figures(path))
	entry := f.id(`WITH e AS (INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) SELECT p.id,r.pay_date,'PAYROLL',x.run_uuid,'half',$2 FROM payroll_runs x JOIN payroll_periods r ON r.id=x.period_id JOIN periods p ON r.pay_date BETWEEN p.start_date AND p.end_date WHERE x.id=$1 ORDER BY p.id DESC LIMIT 1 RETURNING id,source_id),
		k AS (INSERT INTO source_links(module,ref_id,je_id) SELECT 'PAYROLL',source_id,id FROM e)
		SELECT id FROM e`, run, f.company)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,1000,0),($1,$3,0,1000)`, entry, f.accounts["SALARY"], f.accounts["PAYABLE"])
	request := f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run)
	require.Contains(t, f.decide(f.boss, request, "approve"), "applying the result failed")
	f.refused(path+"/post", nil, "exists with another amount")
	f.exec(`UPDATE journal_lines SET debit=(debit>0)::int*t.amount,credit=(credit>0)::int*t.amount FROM (SELECT SUM(gross+employer_bpjs) AS amount FROM payroll_run_lines WHERE run_id=$2) t WHERE je_id=$1`, entry, run)
	f.exec(`UPDATE periods SET status='LOCKED' WHERE $1::date BETWEEN start_date AND end_date`, f.pay) // long ago
	f.press(path+"/post", nil)
	f.exec(`UPDATE periods SET status='OPEN' WHERE $1::date BETWEEN start_date AND end_date`, f.pay)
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
	ayu := f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	_, path := f.run()
	f.press("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(meal)}, "amount": {"500000"}, "from": {"2026-01-01"}})
	recurring := f.id(`SELECT MAX(id) FROM payroll_recurring_components WHERE component_id=$1`, meal)

	f.press("/payroll/tax/openings", url.Values{"year": {"2026"}, "employee": {"E1"}, "months": {"2"}, "gross": {"16000000"}, "pension": {"480000"}, "withheld": {"0"}, "opening_source": {"x"}})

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
		require.Equal(t, who.foreign, who.c.do(http.MethodPost, fmt.Sprintf("/payroll/tax/openings/%d/remove", ayu), url.Values{"year": {"2026"}}, nil).Code, name)
	}
	for _, page := range []string{"/payroll/recurring", "/payroll/tax?year=2026", "/payroll/tax.csv?year=2026"} {
		require.NotContains(t, stranger.do(http.MethodGet, page, nil, nil).Body.String(), "Ayu", page)
	}
	require.NotContains(t, stranger.do(http.MethodGet, "/payroll", nil, nil).Body.String(), f.pay.Format("2006-01"))
}

// TestTheTaxOfTheYearIsSettled: in December, or when somebody leaves, the tax is that of the year less
// what was withheld. It needs reviewed rules and the figures of every month, and can come back.
func TestTheTaxOfTheYearIsSettled(t *testing.T) {
	f := newPayrollSuite(t)
	f.pay = time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	f.setUp()
	first := f.pay.AddDate(0, 0, 1)
	for month := range 2 {
		from := first.AddDate(0, month, 0)
		last := from.AddDate(0, 1, -1)
		f.press("/payroll/settings/periods", url.Values{"period_code": {from.Format("2006-01")}, "starts_on": {from.Format(time.DateOnly)}, "ends_on": {last.Format(time.DateOnly)}, "pay_date": {last.Format(time.DateOnly)}})
	}
	long := time.Date(2023, 2, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", long, 10_000_000)
	f.employee("E2", "Budi", time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), 8_000_000)
	cici := f.employee("E3", "Cici", long, 10_000_000)
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-11-20' WHERE id=$1`, cici)
	calculate := func(code string) (int64, string) {
		period := f.id(`SELECT id FROM payroll_periods WHERE company_id=$1 AND code=$2`, f.company, code)
		f.books(f.pay)
		_, page := f.c.tell("/payroll", url.Values{"period_id": {fmt.Sprint(period)}})
		require.Contains(t, page, "Penggajian")
		return f.run()
	}
	post := func(run int64, path string) {
		f.press(path+"/submit", f.figures(path))
		f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
		require.Equal(t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
	}

	run, path := calculate("2026-10")
	// 10,000,000 with 484,000 from the employer is taxed at 2.5%, 8,387,200 at 1.5%.
	require.Equal(t, "10000000 0 0 0 10000000 400000 262100 0 9337900", f.pays(run, "E1"))
	require.Equal(t, "8000000 0 0 0 8000000 320000 125808 0 7554192", f.pays(run, "E2"))
	post(run, path)

	// Cici leaves in November: rules and figures are missing.
	f.pay = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	run, path = calculate("2026-11")
	f.refused(path+"/calculate", nil, "first enter the rules for the annual PPh 21")
	rules := url.Values{"from_year": {"2026"}, "job_expense": {"5"}, "job_expense_cap": {"500000"}, "tax_rounding": {"1000"}, "source": {"UU 7/2021, PMK 168/2023"}, "upper": {"60000000", "250000000", "500000000", "5000000000"}, "rate": {"5", "15", "25", "30"}}
	f.refused("/payroll/settings/annual-rules", rules, "one last bracket without a limit")
	rules["upper"], rules["rate"] = append(rules["upper"], ""), append(rules["rate"], "35")
	f.press("/payroll/settings/annual-rules", rules)
	rule := f.id(`SELECT id FROM payroll_annual_tax_rules WHERE company_id=$1`, f.company)
	f.refused(path+"/calculate", nil, "first enter the rules for the annual PPh 21")
	f.refused(fmt.Sprintf("/payroll/settings/annual-rules/%d/review", rule), nil, "Somebody else has to review")
	f.user("second", f.company, "payroll.policy.admin")
	second := f.signIn("second")
	require.Contains(t, second.do(http.MethodGet, "/payroll/settings", nil, nil).Body.String(), "≤ Rp 60.000.000")
	require.Equal(t, http.StatusSeeOther, second.do(http.MethodPost, fmt.Sprintf("/payroll/settings/annual-rules/%d/review", rule), nil, nil).Code)
	f.refused(path+"/calculate", nil, "Cici (tax figures of 9 months of this year are missing")
	opening := url.Values{"year": {"2026"}, "employee": {"E3"}, "months": {"9"}, "gross": {"94356000"}, "pension": {"2700000"}, "withheld": {"2358900"}, "opening_source": {"Januari-September, sistem lama"}}
	f.press("/payroll/tax/openings", opening)
	f.press(path+"/calculate", nil)
	// Eleven months of 10,484,000 are 115,324,000. Less 5,500,000 of job expense, 3,300,000 of
	// contributions and 54,000,000 leaves 52,524,000, which owes 2,626,200; 2,621,000 was withheld.
	require.Equal(t, "10000000 0 0 0 10000000 400000 5200 0 9594800", f.pays(run, "E3"))
	require.Equal(t, "10000000 0 0 0 10000000 400000 262100 0 9337900", f.pays(run, "E1"), "Ayu stays")
	post(run, path)

	// December for the others. Budi earned less than what is free of tax and gets all of it back.
	f.pay = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	opening.Set("employee", "E1")
	f.press("/payroll/tax/openings", opening)
	run, path = calculate("2026-12")
	// 125,808,000 less 6,000,000, 3,600,000 and 54,000,000 is 62,208,000: 3,000,000 and 15% of
	// 2,208,000; 2,883,100 was withheld.
	require.Equal(t, "10000000 0 0 0 10000000 400000 448100 0 9151900", f.pays(run, "E1"))
	require.Equal(t, "8000000 0 0 0 8000000 320000 -251616 0 7931616", f.pays(run, "E2"))
	require.Empty(t, f.text(`SELECT COALESCE(MAX(e.name),'') FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number='E3'`, run))
	post(run, path)
	f.refused("/payroll/tax/openings", opening, "was settled in a payroll that was submitted")
	f.refused(fmt.Sprintf("/payroll/settings/annual-rules/%d/delete", rule), nil, "These rules were approved")

	october := fmt.Sprintf("/payroll/%d", f.id(`SELECT MIN(id) FROM payroll_runs WHERE company_id=$1`, f.company))
	f.refused(october+"/reverse", url.Values{"reverse_reason": {"x"}}, "A later payroll calculated PPh 21 with this one")

	page := f.c.do(http.MethodGet, "/payroll/tax?year=2026", nil, nil).Body.String()
	require.Contains(t, page, "3.331.200")
	csv := f.c.do(http.MethodGet, "/payroll/tax.csv?year=2026", nil, nil).Body.String()
	require.Contains(t, csv, "E1,Ayu,,TK/0,12,125808000,3600000,6000000,116208000,54000000,62208000,3331200,3331200,true,0,0,0\n")
	require.Contains(t, csv, "E2,Budi,,TK/0,3,25161600,720000,1258080,23183520,54000000,0,0,0,true,0,0,0\n")
	require.Contains(t, csv, "E3,Cici,,TK/0,11,115324000,3300000,5500000,106524000,54000000,52524000,2626200,2626200,true,0,0,0\n")
	require.NotContains(t, f.c.do(http.MethodGet, "/payroll/tax?year=2025", nil, nil).Body.String(), "Ayu")
}

// TestPayInArrears: what is paid after the period is that of the period: a raise from the next month,
// or an allowance until the last, make no difference. The money goes to the account of the pay day.
func TestPayInArrears(t *testing.T) {
	f := newPayrollSuite(t)
	last := f.pay
	f.pay = last.AddDate(0, 0, 5)
	f.books(f.pay)
	f.setUp()
	f.exec(`UPDATE payroll_periods SET starts_on=DATE_TRUNC('month',$2::date),ends_on=$2 WHERE company_id=$1`, f.company, last)
	meal, _ := f.components()
	ayu := f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	recurring := func(amount string, from, until time.Time) {
		form := url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(meal)}, "amount": {amount}, "from": {from.Format(time.DateOnly)}}
		if !until.IsZero() {
			form.Set("until", until.Format(time.DateOnly))
		}
		f.press("/payroll/recurring", form)
	}
	next := last.AddDate(0, 0, 1)
	recurring("500000", last.AddDate(0, -3, 0), last)
	recurring("600000", next, time.Time{})
	f.exec(`UPDATE payroll_compensation_assignments SET effective_to=$2 WHERE employee_id=$1`, ayu, last)
	f.exec(`INSERT INTO payroll_compensation_assignments(employee_id,base_salary,ptkp_code,bank_code,bank_account_number,bank_account_name,effective_from) VALUES($1,10000000,'TK/0','BNI','999','Ayu',$2)`, ayu, next)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	run, path := f.run()
	require.Contains(t, f.pays(run, "E1"), "8000000 500000 0 0 8500000 ")

	// Ending what holds until then a day earlier leaves the one after it.
	f.press(fmt.Sprintf("/payroll/recurring/%d/end", f.id(`SELECT MIN(id) FROM payroll_recurring_components WHERE component_id=$1`, meal)), url.Values{"last_day": {last.AddDate(0, 0, -1).Format(time.DateOnly)}})
	require.Equal(t, "500000 600000", f.text(`SELECT STRING_AGG(amount::bigint::text,' ' ORDER BY effective_from) FROM payroll_recurring_components WHERE component_id=$1`, meal))
	f.press(path+"/calculate", nil)
	require.Contains(t, f.pays(run, "E1"), "8000000 0 0 0 8000000 ")
	f.press(path+"/submit", f.figures(path))
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	require.Contains(t, f.c.do(http.MethodGet, path+"/bank.csv", nil, nil).Body.String(), "BNI,999")
}

// TestAPayrollIsPaidAndReversed: a payment settles what the ledger owes, once; a mistake is undone; a
// wrong payroll is reversed with its reason, and its period is calculated anew.
func TestAPayrollIsPaidAndReversed(t *testing.T) {
	f := newPayrollSuite(t)
	f.books(shared.BusinessToday())
	f.setUp()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	bank := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,'ASSET',$2) RETURNING id`, "BANK"+f.suffix[len(f.suffix)-9:], f.company)
	account := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Bank Gaji','777','IDR',$2) RETURNING id`, f.company, bank)
	period := fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))
	post := func() (int64, string) {
		f.press("/payroll", url.Values{"period_id": {period}})
		run, path := f.run()
		f.press(path+"/submit", f.figures(path))
		f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
		return run, path
	}
	balance := func(account int64) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2`, f.company, account)
	}
	run, path := post()
	require.Equal(t, "-7554192", balance(f.accounts["PAYABLE"]))
	today := shared.BusinessToday()
	uses := func(module string) error { // money that is owed keeps payroll on
		return modules.NewStore(f.pool).Switch(t.Context(), f.company, f.id(`SELECT MIN(id) FROM users`), module, false)
	}
	require.ErrorContains(t, uses("payroll"), "record its payment first")
	pay := url.Values{"bank_account_id": {fmt.Sprint(account)}, "paid_on": {today.AddDate(0, 0, 1).Format(time.DateOnly)}}
	f.refused(path+"/pay", pay, "today at the latest")
	pay.Set("paid_on", today.Format(time.DateOnly))

	// Two people record it at the same moment.
	require.Equal(t, 1, f.atOnce("paymaster", path+"/pay", pay))
	require.Equal(t, "0 -7554192", balance(f.accounts["PAYABLE"])+" "+balance(bank))
	require.Contains(t, f.c.do(http.MethodGet, path, nil, nil).Body.String(), "Bank Gaji · 777")
	require.NoError(t, uses("payroll"))
	require.NoError(t, modules.NewStore(f.pool).Switch(t.Context(), f.company, f.id(`SELECT MIN(id) FROM users`), "payroll", true))
	f.refused(path+"/reverse", url.Values{"reverse_reason": {"x"}}, "undo the payment first")
	f.refused(path+"/pay/undo", url.Values{"undo_reason": {" "}}, "Say why")
	f.press(path+"/pay/undo", url.Values{"undo_reason": {"wrong bank"}})
	require.Equal(t, "-7554192 0", balance(f.accounts["PAYABLE"])+" "+balance(bank))
	f.press(path+"/pay", pay) // it can be paid again
	require.Equal(t, "0 -7554192", balance(f.accounts["PAYABLE"])+" "+balance(bank))
	f.press(path+"/pay/undo", url.Values{"undo_reason": {"it was not paid at all"}})

	// The salary was wrong.
	f.press(path+"/reverse", url.Values{"reverse_reason": {"gaji Ayu keliru"}})
	for name, id := range f.accounts {
		require.Equal(t, "0", balance(id), name)
	}
	page := f.c.do(http.MethodGet, path, nil, nil).Body.String()
	require.Contains(t, page, "gaji Ayu keliru")
	require.NotContains(t, page, path+"/pay")
	require.Equal(t, http.StatusConflict, f.c.do(http.MethodGet, path+"/bank.csv", nil, nil).Code)
	require.Equal(t, "REVERSED CANCELLED OPEN", f.text(`SELECT r.status||' '||b.status||' '||p.status FROM payroll_runs r JOIN payroll_payment_batches b ON b.run_id=r.id JOIN payroll_periods p ON p.id=r.period_id WHERE r.id=$1`, run))
	f.refused(path+"/reverse", url.Values{"reverse_reason": {"again"}}, "Not possible in this status")
	repo := payroll.NewRepository(f.pool)
	pending, err := repo.PendingPayslips(t.Context(), run)
	require.NoError(t, err)
	require.Empty(t, pending, "nobody gets the payslip any more")
	sent, err := repo.DeliverPayslipOnce(t.Context(), f.company, f.id(`SELECT s.id FROM payroll_payslips s JOIN payroll_run_lines l ON l.id=s.run_line_id WHERE l.run_id=$1`, run), func(context.Context, payroll.PayslipRecord) error { return errors.New("mailed") })
	require.NoError(t, err)
	require.False(t, sent)
	years, err := repo.TaxYears(t.Context(), f.company, f.pay.Year())
	require.NoError(t, err)
	require.Empty(t, years, "it is no income")

	// The period has another run, which is posted beside the reversed one.
	f.exec(`UPDATE payroll_compensation_assignments SET base_salary=7000000 WHERE employee_id=(SELECT id FROM hr_employees WHERE company_id=$1)`, f.company)
	next, nextPath := post()
	require.NotEqual(t, run, next)
	require.Contains(t, f.pays(next, "E1"), "7000000 0 0 0 7000000 ")
	require.Equal(t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, next))
	require.Equal(t, f.text(`SELECT (-net_pay)::bigint::text FROM payroll_run_lines WHERE run_id=$1`, next), balance(f.accounts["PAYABLE"]))

	// A run of an earlier release does not say which account it used. The settings name another one now.
	f.exec(`UPDATE payroll_payment_batches SET payable_account_id=NULL WHERE run_id=$1`, next)
	settings := url.Values{"salary_account_id": {fmt.Sprint(f.accounts["SALARY"])}, "employer_bpjs_account_id": {fmt.Sprint(f.accounts["EMPLOYER"])}, "payable_account_id": {fmt.Sprint(f.accounts["COOP"])}, "pph21_account_id": {fmt.Sprint(f.accounts["PPH21"])}, "bpjs_account_id": {fmt.Sprint(f.accounts["BPJS"])}}
	f.press("/payroll/settings/accounts", settings)
	f.refused(nextPath+"/pay", pay, "used another account for payroll payable")
	settings.Set("payable_account_id", fmt.Sprint(f.accounts["BPJS"])) // credited, too, but for another part
	f.press("/payroll/settings/accounts", settings)
	f.refused(nextPath+"/pay", pay, "used another account for payroll payable")
	settings.Set("payable_account_id", fmt.Sprint(f.accounts["PAYABLE"]))
	f.press("/payroll/settings/accounts", settings)
	f.press(nextPath+"/pay", pay)
	require.Equal(t, "0", balance(f.accounts["PAYABLE"]))
	f.press(nextPath+"/pay/undo", url.Values{"undo_reason": {"x"}})

	// What is paid next month is taken back next month, or both months are wrong.
	later := today.AddDate(0, 1, 0)
	f.books(later)
	f.exec(`UPDATE payroll_periods SET pay_date=$2 WHERE id=$1`, period, later)
	f.exec(`UPDATE journal_entries SET date=$2,period_id=(SELECT id FROM periods WHERE $2::date BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1) WHERE id=(SELECT journal_entry_id FROM payroll_runs WHERE id=$1)`, next, later)
	inMonth := func(day time.Time) string {
		return f.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint::text FROM journal_entries e JOIN journal_lines l ON l.je_id=e.id WHERE e.company_id=$1 AND l.account_id=$2 AND DATE_TRUNC('month',e.date)=DATE_TRUNC('month',$3::date)`, f.company, f.accounts["SALARY"], day)
	}
	now := inMonth(today)
	require.Equal(t, "7000000", inMonth(later))
	f.press(nextPath+"/reverse", url.Values{"reverse_reason": {"x"}})
	require.Equal(t, now+" 0", inMonth(today)+" "+inMonth(later))
	next, nextPath = post()
	require.Equal(t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, next))

	// Only those who may post do any of it.
	f.user("clerk", f.company, "payroll.view", "payroll.process")
	clerk := f.signIn("clerk")
	for _, action := range []string{"/pay", "/pay/undo", "/reverse"} {
		require.Equal(t, http.StatusForbidden, clerk.do(http.MethodPost, nextPath+action, pay, nil).Code, action)
	}
	require.NotContains(t, clerk.do(http.MethodGet, nextPath, nil, nil).Body.String(), nextPath+"/reverse")
}

// annualRule enters rules for the tax of a year and has them approved.
func (f *payrollSuite) annualRule(limit string) {
	f.t.Helper()
	f.press("/payroll/settings/annual-rules", url.Values{"from_year": {"2026"}, "job_expense": {"5"}, "job_expense_cap": {limit}, "tax_rounding": {"1000"}, "source": {"PMK 168/2023"}, "upper": {"60000000", ""}, "rate": {"5", "15"}})
	rule := f.id(`SELECT MAX(id) FROM payroll_annual_tax_rules WHERE company_id=$1`, f.company)
	require.Equal(f.t, http.StatusSeeOther, f.signIn("second").do(http.MethodPost, fmt.Sprintf("/payroll/settings/annual-rules/%d/review", rule), nil, nil).Code)
}

func (f *payrollSuite) period(code, from, until, paid string) string {
	f.t.Helper()
	day, err := time.Parse(time.DateOnly, paid)
	require.NoError(f.t, err)
	f.books(day)
	f.press("/payroll/settings/periods", url.Values{"period_code": {code}, "starts_on": {from}, "ends_on": {until}, "pay_date": {paid}})
	return fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1 AND code=$2`, f.company, code))
}

func (f *payrollSuite) post() int64 {
	f.t.Helper()
	run, path := f.run()
	f.press(path+"/submit", f.figures(path))
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	require.Equal(f.t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
	return run
}

// TestAYearInWhichPeopleComeAndGo: somebody comes back in the year in which they left, somebody's leaving
// is recorded after their last payroll, a month is paid in two parts, and the rules had a mistake.
func TestAYearInWhichPeopleComeAndGo(t *testing.T) {
	f := newPayrollSuite(t)
	f.pay = time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)
	f.books(f.pay)
	f.setUp()
	f.user("second", f.company, "payroll.policy.admin")
	march := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", march, 8_000_000)
	budi, cici := f.employee("E2", "Budi", march, 8_000_000), f.employee("E3", "Cici", march, 8_000_000)
	month := func(m int) {
		from := time.Date(2026, time.Month(m), 1, 0, 0, 0, 0, time.UTC)
		until := from.AddDate(0, 1, -1).Format(time.DateOnly)
		id := fmt.Sprint(f.id(`SELECT COALESCE(MAX(id),0) FROM payroll_periods WHERE company_id=$1 AND code=$2`, f.company, from.Format("2006-01")))
		if id == "0" {
			id = f.period(from.Format("2006-01"), from.Format(time.DateOnly), until, until)
		}
		f.press("/payroll", url.Values{"period_id": {id}})
	}
	for m := 3; m <= 5; m++ {
		month(m)
		f.post()
	}

	// Budi leaves in June, which is settled with rules that have a mistake: he gets all of it back.
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-06-15' WHERE id=$1`, budi)
	f.annualRule("5000000")
	month(6)
	require.Equal(t, "8000000 0 0 0 8000000 320000 -377424 0 8057424", f.pays(f.post(), "E2"))
	f.annualRule("500000")
	require.Contains(t, f.c.do(http.MethodGet, "/payroll/settings", nil, nil).Body.String(), "Diganti / Replaced")
	for m := 7; m <= 9; m++ {
		month(m)
		require.Zero(t, f.id(`SELECT COUNT(*) FROM payroll_run_lines WHERE run_id=$1 AND employee_id=$2`, f.post(), budi), "settled already")
	}

	// He comes back in October. Cici leaves in November, which HR records when it has been paid.
	f.exec(`UPDATE hr_employees SET termination_date=NULL WHERE id=$1`, budi)
	f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,status,employment_type,valid_from,valid_to) VALUES($1,$2,'ACTIVE','PERMANENT','2026-03-01','2026-06-15'),($1,$2,'INACTIVE','PERMANENT','2026-06-16','2026-09-30'),($1,$2,'ACTIVE','PERMANENT','2026-10-01',NULL)`, f.company, budi)
	for m := 10; m <= 11; m++ {
		month(m)
		require.Contains(t, f.pays(f.post(), "E3"), " 125808 0 7554192")
	}
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-11-20' WHERE id=$1`, cici)
	require.Regexp(t, `(?s)Cici.*Left, not settled`, f.c.do(http.MethodGet, "/payroll/tax?year=2026", nil, nil).Body.String())

	// December is paid in two parts. The second waits for the first, and nobody pays the first after
	// it. Opening figures cannot repeat what was paid here.
	first := f.period("2026-12a", "2026-12-01", "2026-12-15", "2026-12-15")
	second := f.period("2026-12b", "2026-12-16", "2026-12-31", "2026-12-31")
	opening := url.Values{"year": {"2026"}, "employee": {"E1"}, "months": {"12"}, "gross": {"1000000"}, "pension": {"0"}, "withheld": {"0"}, "opening_source": {"x"}}
	f.press("/payroll/tax/openings", opening)
	f.press("/payroll", url.Values{"period_id": {first}})
	_, path := f.run()
	f.refused(path+"/calculate", nil, "Ayu (the opening figures of the tax are for more months than were not paid here)")
	f.press(fmt.Sprintf("/payroll/tax/openings/%d/remove", f.id(`SELECT id FROM hr_employees WHERE company_id=$1 AND employee_number='E1'`, f.company)), url.Values{"year": {"2026"}})
	f.press(path+"/calculate", nil)
	f.press("/payroll", url.Values{"period_id": {second}})
	_, later := f.run()
	f.refused(later+"/calculate", nil, "Ayu (the payroll of period 2026-12a is not posted yet)")

	// Cici gets a line of her own. Nine months of 8,387,200 less 3,774,240, 2,160,000 and 54,000,000 are
	// 15,550,560, which owes 777,500; 1,132,272 was withheld.
	run := f.id(`SELECT MIN(r.id) FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.company_id=$1 AND p.code='2026-12a'`, f.company)
	require.Equal(t, "0 0 0 0 0 0 -354772 0 354772", f.pays(run, "E3"))
	// Budi worked seven months: 58,710,400 less 2,935,520, 1,680,000 and 54,000,000 are 94,880, which
	// owes 4,700. Of what was withheld before June he has everything back, and 251,616 since.
	require.Equal(t, "8000000 0 0 0 8000000 320000 -246916 0 7926916", f.pays(run, "E2"))
	require.EqualValues(t, f.id(`SELECT MAX(id) FROM payroll_annual_tax_rules WHERE company_id=$1`, f.company), f.id(`SELECT MIN((breakdown->'Annual'->>'RuleID')::bigint) FROM payroll_run_lines WHERE run_id=$1`, run), "the corrected rules")
	f.press(path+"/submit", f.figures(path))
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	f.press(later+"/calculate", nil)
	f.post()
	page := f.c.do(http.MethodGet, "/payroll/tax?year=2026", nil, nil).Body.String()
	require.NotContains(t, page, "Left, not settled")
	years, err := payroll.NewRepository(f.pool).TaxYears(t.Context(), f.company, 2026)
	require.NoError(t, err)
	require.Len(t, years, 3)
	for _, y := range years {
		require.True(t, y.Final, y.Name)
		require.Equal(t, y.Owed, y.Withheld, y.Name)
	}

	// Whoever settles too late is told which payroll went ahead.
	f.press(later+"/reverse", url.Values{"reverse_reason": {"x"}})
	f.press(path+"/reverse", url.Values{"reverse_reason": {"x"}})
	f.press("/payroll", url.Values{"period_id": {second}})
	_, later = f.run()
	f.refused(later+"/calculate", nil, "period 2026-12a is not posted yet")
}

// TestTheTaxOfAYearPaidInArrears: the salary of November is paid in December, the first time with
// Odyssey. Who has worked before needs opening figures, and who was hired in November does not.
func TestTheTaxOfAYearPaidInArrears(t *testing.T) {
	f := newPayrollSuite(t)
	f.pay = time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)
	f.books(f.pay)
	f.setUp()
	f.press(fmt.Sprintf("/payroll/settings/periods/%d/remove", f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)), nil)
	f.user("second", f.company, "payroll.policy.admin")
	f.annualRule("500000")
	f.employee("E1", "Ayu", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), 8_000_000)
	f.employee("E2", "Budi", time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), 8_000_000)
	period := f.period("2026-11", "2026-11-01", "2026-11-30", "2026-12-05")
	f.press("/payroll", url.Values{"period_id": {period}})
	run, path := f.run()
	w := f.c.do(http.MethodPost, path+"/calculate", nil, nil)
	require.Contains(t, w.Body.String(), "Cannot be calculated: Ayu (tax figures of 11 months")
	require.NotContains(t, w.Body.String(), "Budi (")
	f.press("/payroll/tax/openings", url.Values{"year": {"2026"}, "employee": {"E1"}, "months": {"11"}, "gross": {"92259200"}, "pension": {"2640000"}, "withheld": {"1383888"}, "opening_source": {"x"}})
	f.press(path+"/calculate", nil)
	// 100,646,400 less 5,032,320, 2,880,000 and 54,000,000 are 38,734,080: 1,936,700.
	require.Contains(t, f.pays(run, "E1"), " 552812 0 ")
	require.Contains(t, f.pays(run, "E2"), " 0 0 7680000")
}

// TestMonthsThatWerePaidElsewhere: a trial payroll that was rejected, a month that was paid with another
// system, somebody whose salary was entered late, and a leaver whose tax was settled by hand. None of
// them is forgotten, and none of them stops the others for ever.
func TestMonthsThatWerePaidElsewhere(t *testing.T) {
	f := newPayrollSuite(t)
	f.pay = time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	f.setUp()
	f.press("/payroll/settings/policies", url.Values{"policy_from": {"2026-10-01"}, "divisor": {"173"}, "overtime_base": {"base"}, "first_hour": {"1.5"}, "later_hours": {"2"}, "risk_class": {"LOW"}, "rounding": {"100"}})
	f.user("second", f.company, "payroll.policy.admin")
	f.annualRule("500000")
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", october, 8_000_000)
	budi := f.employee("E2", "Budi", october, 8_000_000)
	cici := f.employee("E3", "Cici", october, 8_000_000)
	dewi := f.employee("E4", "Dewi", october, 8_000_000)
	f.exec(`UPDATE payroll_compensation_assignments SET effective_from=DATE '2026-12-01' WHERE employee_id=$1`, dewi)
	f.exec(`UPDATE hr_employees SET department_id=$2 WHERE id=$1`, cici, f.id(`INSERT INTO hr_departments(company_id,code,name) VALUES($1,'ALONE','Alone') RETURNING id`, f.company))

	// October was paid with the old system, and tried here once.
	trial := fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))
	f.press("/payroll", url.Values{"period_id": {trial}})
	run, path := f.run()
	f.press(path+"/submit", f.figures(path))
	f.refused("/payroll/settings/periods/"+trial+"/elsewhere", url.Values{"elsewhere_reason": {"x"}}, "was submitted or posted")
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "reject")
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-11-20' WHERE id=$1`, budi)
	november := f.period("2026-11", "2026-11-01", "2026-11-30", "2026-11-30")
	f.press("/payroll", url.Values{"period_id": {november}})
	_, next := f.run()
	f.refused(next+"/calculate", nil, "Budi (the payroll of period 2026-10 is not posted yet)")
	f.press("/payroll/settings/periods/"+trial+"/elsewhere", url.Values{"elsewhere_reason": {"dibayar dengan sistem lama"}})
	require.Contains(t, f.c.do(http.MethodGet, "/payroll/settings", nil, nil).Body.String(), "Not paid here")
	f.refused(path+"/calculate", nil, "This period is done")
	f.refused(next+"/calculate", nil, "Budi (tax figures of 1 months of this year are missing")
	opening := url.Values{"year": {"2026"}, "employee": {"E2"}, "months": {"1"}, "gross": {"8387200"}, "pension": {"240000"}, "withheld": {"125808"}, "opening_source": {"sistem lama"}}
	f.press("/payroll/tax/openings", opening)
	f.press(next+"/calculate", nil)
	f.post()

	// Cici left in November, too, and was alone in her department. What she gets back is not rounded:
	// 125,808 of October, which she has from the opening figures, and of November.
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-11-25' WHERE id=$1`, cici)
	for _, number := range []string{"E1", "E3"} {
		opening.Set("employee", number)
		f.press("/payroll/tax/openings", opening)
	}
	december := f.period("2026-12", "2026-12-01", "2026-12-31", "2026-12-31")
	f.press("/payroll", url.Values{"period_id": {december}})
	run, path = f.run()
	page := func() string { return f.c.do(http.MethodGet, path, nil, nil).Body.String() }

	// Dewi worked since October, and nobody was asked what she had until December.
	f.refused(path+"/calculate", nil, "Cannot be calculated: Dewi (tax figures of 2 months of this year are missing")
	opening.Set("employee", "E4")
	f.press("/payroll/tax/openings", opening)
	f.refused(path+"/calculate", nil, "Dewi (tax figures of 1 months")
	opening.Set("months", "2")
	f.press("/payroll/tax/openings", opening)
	f.press(path+"/calculate", nil)
	require.Equal(t, "0 0 0 0 0 0 -251616 0 251616", f.pays(run, "E3"))
	require.Regexp(t, `(?s)Not paid by this run, but given back what was withheld too much.*Cici`, page())

	// Somebody has settled it with her by hand; then again they have not.
	settled := fmt.Sprintf("/payroll/tax/settled/%d", cici)
	f.refused(fmt.Sprintf("/payroll/tax/settled/%d", dewi), url.Values{"year": {fmt.Sprint(time.Now().Year())}, "settled_reason": {"x"}}, "Only for somebody who has left")
	f.press(settled, url.Values{"year": {"2026"}, "settled_reason": {"dibayar tunai"}})
	f.press(path+"/calculate", nil)
	require.NotContains(t, page(), "Cici")
	require.Contains(t, f.c.do(http.MethodGet, "/payroll/tax?year=2026", nil, nil).Body.String(), "Settled elsewhere")
	f.press(settled, url.Values{"year": {"2026"}})
	f.press(path+"/calculate", nil)
	f.press(path+"/submit", f.figures(path))
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	require.Equal(t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
	require.Equal(t, f.text(`SELECT SUM(-net_pay)::bigint::text FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id WHERE r.company_id=$1 AND r.status='POSTED'`, f.company),
		f.text(`SELECT SUM(l.debit-l.credit)::bigint::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2`, f.company, f.accounts["PAYABLE"]))
	f.refused(settled, url.Values{"year": {"2026"}, "settled_reason": {"x"}}, "was settled in a payroll that was submitted")
}
