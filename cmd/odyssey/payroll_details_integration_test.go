//go:build integration

package main

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOvertimeOnARestDayHasItsOwnRates: a Saturday, a holiday, and the day off of somebody who works in shifts.
func TestOvertimeOnARestDayHasItsOwnRates(t *testing.T) {
	f := newTaxYear(t, time.September)
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ann := f.employee("E1", "Ann", since, 1_730_000)
	bob := f.employee("E2", "Bob", since, 1_730_000)
	policy := func(hours, first, next, later string) url.Values {
		return url.Values{"policy_from": {"2026-09-01"}, "divisor": {"173"}, "overtime_base": {"base"}, "first_hour": {"1.5"}, "later_hours": {"2"}, "risk_class": {"LOW"}, "rounding": {"1"}, "rest_hours": {hours}, "rest_first": {first}, "rest_next": {next}, "rest_later": {later}}
	}
	f.refused("/payroll/settings/policies", policy("8", "2", "3", ""), "leave all of them empty")
	f.refused("/payroll/settings/policies", policy("x", "2", "3", "4"), "leave all of them empty")
	overtime := func(who int64, day string, minutes int) {
		f.exec(`INSERT INTO hr_overtime_requests(company_id,employee_id,worked_on,minutes,reason,status) VALUES($1,$2,$3::date,$4,'x','APPROVED')`, f.company, who, day, minutes)
	}
	// Tuesday, a holiday on a Wednesday, and a Saturday. Bob works from Wednesday to Sunday.
	shift := f.id(`INSERT INTO hr_shifts(company_id,code,name,start_time,end_time,work_days) VALUES($1,'W','W','08:00','16:00','{3,4,5,6,7}') RETURNING id`, f.company)
	f.exec(`INSERT INTO hr_employee_shifts(company_id,employee_id,shift_id,valid_from) VALUES($1,$2,$3,'2026-09-01')`, f.company, bob, shift)
	f.exec(`INSERT INTO hr_holidays(company_id,holiday_date,name) VALUES($1,'2026-09-16','Hari')`, f.company)
	for _, who := range []int64{ann, bob} {
		overtime(who, "2026-09-15", 120)
		overtime(who, "2026-09-16", 540)
		overtime(who, "2026-09-19", 60)
	}
	run, path := f.draft(time.September)
	paid := func() string {
		return f.text(`SELECT STRING_AGG(l.overtime::bigint::text,' ' ORDER BY e.employee_number) FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1`, run)
	}
	// 10,000 an hour: 35,000 for two hours, 175,000 for nine, 15,000 for one.
	require.Equal(t, "225000 225000", paid(), "like working days until the company says otherwise")
	require.Contains(t, f.press("/payroll/settings/policies", policy("8", "2", "3", "4")), "× 2 (8")
	page := f.see("/payroll/settings")
	require.Contains(t, page, `name="rest_later" inputmode="decimal" value="4"`, "new rules begin with those that hold")
	require.Contains(t, page, `name="divisor" inputmode="numeric" required value="173"`)
	f.press(path+"/calculate", nil)
	// Ann: 35,000 + 190,000 + 20,000. Bob: 40,000 on his day off, 190,000, and 15,000 on a Saturday that he works.
	require.Equal(t, "245000 245000", paid())
	f.exec(`DELETE FROM hr_overtime_requests WHERE worked_on='2026-09-16' AND company_id=$1`, f.company)
	overtime(ann, "2026-09-26", 60)
	f.press(path+"/calculate", nil)
	require.Equal(t, "75000 55000", paid())
	require.Contains(t, f.see("/hr/reports/overtime-cost.csv?from=2026-09-01&to=2026-09-30"), "130000")
}

// TestWhatARunSaysAboutPeople who are left out, whose status changed, and whose overtime waits.
func TestWhatARunSaysAboutPeople(t *testing.T) {
	f := newTaxYear(t, time.September)
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ann := f.employee("E1", "Ann", since, 8_000_000)
	f.exec(`UPDATE hr_employees SET status='INACTIVE' WHERE id=$1`, f.employee("E2", "Idle", since, 8_000_000))
	_, path := f.draft(time.September)
	page := f.see(path)
	require.Contains(t, page, "inactive without a last working day")
	require.Contains(t, page, "E2 · Idle")
	require.NotContains(t, page, "PTKP status changed")
	f.post()
	require.NotContains(t, f.see(path), "inactive without a last working day", "it is done")

	f.exec(`UPDATE payroll_compensation_assignments SET effective_to='2026-09-30' WHERE employee_id=$1`, ann)
	f.exec(`INSERT INTO payroll_compensation_assignments(employee_id,base_salary,ptkp_code,bank_code,bank_account_number,bank_account_name,effective_from) VALUES($1,8000000,'K/0','BCA','1','x','2026-10-01')`, ann)
	_, path = f.draft(time.October)
	require.Contains(t, f.see(path), "E1 · Ann · TK/0 → K/0")

	f.press(path+"/submit", f.figures(path))
	policy := f.id(`SELECT id FROM approval_policies WHERE company_id=$1 LIMIT 1`, f.company)
	request := f.id(`INSERT INTO approval_requests(policy_id,module,document_id,company_id,requester_id,status,current_step) VALUES($1,'OVERTIME',1,$2,$3,'APPROVED',1) RETURNING id`, policy, f.company, f.buyer)
	require.NotContains(t, f.see(path), "This overtime was approved")
	f.exec(`INSERT INTO hr_overtime_requests(company_id,employee_id,worked_on,minutes,reason,status,approval_request_id) VALUES($1,$2,'2026-10-07',90,'x','PENDING',$3)`, f.company, ann, request)
	require.Contains(t, f.see(path), "This overtime was approved")
	require.Contains(t, f.see(path), "E1 · Ann · 2026-10-07 · 90 min")
}

// TestAYearWithAFormerEmployerAndZakat: both are in the tax of December, and nobody changes them afterwards.
func TestAYearWithAFormerEmployerAndZakat(t *testing.T) {
	f := newTaxYear(t, time.November)
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ann", since, 30_000_000)
	f.employee("E2", "Bob", since, 30_000_000)
	component := func(form url.Values) int64 {
		f.press("/payroll/settings/components", form)
		return f.id(`SELECT id FROM payroll_components WHERE company_id=$1 AND code=$2`, f.company, form.Get("code"))
	}
	f.refused("/payroll/settings/components", url.Values{"code": {"BONUS"}, "name": {"Bonus"}, "kind": {"EARNING"}, "religious": {"1"}}, "Only a deduction can be zakat")
	zakat := component(url.Values{"code": {"ZAKAT"}, "name": {"Zakat"}, "kind": {"DEDUCTION"}, "account_id": {fmt.Sprint(f.accounts["COOP"])}, "religious": {"1"}})
	f.press("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(zakat)}, "amount": {"750000"}, "from": {"2026-11-01"}})
	former := func(net, withheld string) url.Values {
		return url.Values{"year": {"2026"}, "former_employee": {"E1"}, "former_net": {net}, "former_withheld": {withheld}, "former_source": {"1.1-01.26-0000001 PT Lama"}}
	}
	f.refused("/payroll/tax/former", former("100", "200"), "cannot exceed the net income")
	f.press("/payroll/tax/former", former("100000000", "3000000"))
	require.Contains(t, f.see("/payroll/tax?year=2026"), "With a former employer")
	f.draft(time.November)
	f.post()
	run, _ := f.draft(time.December)
	year := func(number string) string {
		return f.text(`SELECT CONCAT_WS(' ',a->>'GrossIncome',a->>'JobExpense',a->>'PensionContribution',a->>'MandatoryReligiousContribution',a->>'NetIncome',a->>'TaxableIncome',a->>'AnnualPPh21',a->>'WithheldBeforeLastTaxPeriod') FROM (SELECT l.breakdown->'Annual' AS a FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number=$2) x`, run, number)
	}
	var gross, expense, pension, religious, net, taxable, tax, withheld int64
	read := func(number string) {
		_, err := fmt.Sscan(year(number), &gross, &expense, &pension, &religious, &net, &taxable, &tax, &withheld)
		require.NoError(t, err)
	}
	read("E2")
	without, bob := withheld, net
	require.Zero(t, religious)
	require.Zero(t, taxable-max(net-54_000_000, 0)/1000*1000)
	read("E1")
	require.EqualValues(t, 1_500_000, religious, "of both months")
	// What was deducted as zakat stays so, although the component is used for something else since.
	f.exec(`UPDATE payroll_components SET religious=FALSE WHERE id=$1`, zakat)
	f.press(fmt.Sprintf("/payroll/%d/calculate", run), nil)
	require.Equal(t, "750000", f.text(`SELECT l.breakdown->'Annual'->>'MandatoryReligiousContribution' FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number='E1'`, run))
	f.exec(`UPDATE payroll_components SET religious=TRUE WHERE id=$1`, zakat)
	f.press(fmt.Sprintf("/payroll/%d/calculate", run), nil)
	require.Equal(t, bob-1_500_000+100_000_000, net)
	require.Equal(t, (net-54_000_000)/1000*1000, taxable)
	require.Equal(t, without+3_000_000, withheld)
	require.Equal(t, 60_000_000*5/100+(taxable-60_000_000)*15/100, tax)
	f.post()
	f.refused("/payroll/tax/former", former("1", "0"), "settled in a payroll that was submitted")
	csv := f.see("/payroll/tax.csv?year=2026")
	require.Contains(t, csv, "true,1500000,100000000,3000000")
}

// TestOpeningFiguresOfMany: all lines or none, and each mistake by its line.
func TestOpeningFiguresOfMany(t *testing.T) {
	f := newTaxYear(t, time.October)
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ann", since, 8_000_000)
	f.employee("E2", "Bob", since, 8_000_000)
	paste := func(lines string) url.Values {
		return url.Values{"year": {"2026"}, "import_source": {"old system"}, "openings": {lines}}
	}
	stored := func() string {
		return f.text(`SELECT COALESCE(STRING_AGG(CONCAT_WS(' ',e.employee_number,o.months,o.gross::bigint,o.pension::bigint,o.withheld::bigint,o.source),'; ' ORDER BY e.employee_number),'-') FROM payroll_tax_openings o JOIN hr_employees e ON e.id=o.employee_id WHERE e.company_id=$1`, f.company)
	}
	f.refused("/payroll/tax/openings/import", paste("E1\t9\t72.000.000\t2160000\t900000\nE9\t9\t1\t0\t0\n\nE2\t9\tx\t0\t0\nE1\t9\t1\t0\t0"), "line 2: No employee has this number; line 4: Column 3 is not an amount in whole rupiah; line 5: this employee is on line 1 already")
	require.Equal(t, "-", stored())
	f.refused("/payroll/tax/openings/import", paste("E1;9;1"), "line 1: Fill in five columns")
	f.press("/payroll/tax/openings/import", paste("E1\t9\t72.000.000\t2160000\t900000\r\nE2\t9\t\"80,000,000\"\t0\t0\t\t\r\n"))
	require.Equal(t, "E1 9 72000000 2160000 900000 old system; E2 9 80000000 0 0 old system", stored())
	f.press("/payroll/tax/openings/import", paste("e1;8;64000000;0;0"))
	require.Equal(t, "E1 8 64000000 0 0 old system; E2 9 80000000 0 0 old system", stored())
}

// TestTheRecordOfAPayrollStays: deductions, payslips and payments of a posted run are not changed.
func TestTheRecordOfAPayrollStays(t *testing.T) {
	f := newTaxYear(t, time.September)
	f.employee("E1", "Ann", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), 8_000_000)
	_, loan := f.components()
	f.press("/payroll/recurring", url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(loan)}, "amount": {"1000"}, "from": {"2026-09-01"}})
	f.draft(time.September)
	run := f.post()
	bank := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'B',$2,'IDR',$3) RETURNING id`, f.company, f.suffix, f.accounts["PAYABLE"])
	f.exec(`INSERT INTO payroll_payments(run_id,bank_account_id,paid_on,amount,created_by) VALUES($1,$2,'2026-09-30',1,$3)`, run, bank, f.buyer)
	of := `(SELECT id FROM payroll_run_lines WHERE run_id=$1)`
	for _, change := range []string{
		`UPDATE payroll_run_deductions SET amount=2 WHERE run_line_id IN ` + of, `DELETE FROM payroll_run_deductions WHERE run_line_id IN ` + of,
		`DELETE FROM payroll_payslips WHERE run_line_id IN ` + of, `UPDATE payroll_payments SET amount=2 WHERE run_id=$1`, `DELETE FROM payroll_payments WHERE run_id=$1`,
	} {
		tag, err := f.pool.Exec(t.Context(), change, run)
		require.Error(t, err, "%s: %d", change, tag.RowsAffected())
	}
	f.exec(`UPDATE payroll_payments SET undone_by=$2,undone_at=NOW(),undone_reason='x' WHERE run_id=$1`, run, f.buyer)
	_, err := f.pool.Exec(t.Context(), `UPDATE payroll_payments SET undone_reason='y' WHERE run_id=$1`, run)
	require.Error(t, err, "once")
}

// TestSomebodyStandsInForAnApproverWhoHasLeft: only where nobody can decide, and never whoever names them or asks.
func TestSomebodyStandsInForAnApproverWhoHasLeft(t *testing.T) {
	f := newApprovalSuite(t, "full")
	only := f.user("only", f.company, "approvals.inbox")
	carl := f.user("carl", f.company, "approvals.inbox")
	clerk := f.user("clerk", f.company, "procurement.view")
	boss := f.user("chief", f.company, "approvals.inbox", "approvals.policy.admin")
	admin := f.signIn("chief")
	f.policy(false, 1, &only, nil)
	order := f.order()
	f.submit(order)
	request := f.request(order)
	name := func(who int64, reason string) string {
		for range 4 { // what was said before
			f.see(admin, "/approvals")
		}
		_, page := admin.tell("/approvals/policies", url.Values{"request_id": {fmt.Sprint(request)}, "stand_in": {fmt.Sprint(who)}, "reason": {reason}})
		return page
	}
	require.NotContains(t, f.see(admin, "/approvals/policies"), "Nobody can decide these")
	require.Contains(t, name(carl, "x"), "Somebody can still decide this request")
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, only)
	require.Contains(t, f.see(admin, "/approvals/policies"), fmt.Sprintf("PO #%d", order))
	require.Contains(t, name(boss, "x"), "Choose somebody else")
	require.Contains(t, name(f.buyer, "x"), "Choose somebody else", "who asked for it")
	require.Contains(t, name(clerk, "x"), "Choose somebody else", "may not approve")
	require.Contains(t, name(carl, " "), "Say why")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM approval_stand_ins WHERE request_id=$1`, request))
	require.Contains(t, name(carl, "Only has left"), "waits for their decision now")
	require.NotContains(t, f.see(admin, "/approvals/policies"), "Nobody can decide these")
	f.refresh("full")
	require.Equal(t, "Only has left", f.text(`SELECT reason FROM approval_stand_ins WHERE request_id=$1 AND user_id=$2 AND named_by=$3`, request, carl, boss))
	f.decide(f.signIn("carl"), request, "approve")
	require.Equal(t, "APPROVED", f.status(order))

	// Whoever named them does not decide for them while they are away, whenever that was arranged, and neither does the
	// requester, also where the policy lets requesters approve.
	f.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, only)
	f.policy(true, 1, &only, nil)
	away := f.order()
	f.submit(away)
	request = f.request(away)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, only)
	require.Contains(t, name(f.buyer, "x"), "Choose somebody else")
	delegate := func(to int64) {
		f.exec(`UPDATE approval_delegations SET is_active=FALSE WHERE delegator_id=$1`, carl)
		f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')`, carl, to)
	}
	delegate(boss)
	require.Contains(t, name(carl, "x"), "waits for their decision now")
	require.NotContains(t, f.decide(admin, request, "approve"), "APPROVED")
	require.NotEqual(t, "APPROVED", f.status(away), "not by whoever named them")
	delegate(f.buyer)
	f.refresh("full")
	f.decide(f.buyerClient, request, "approve")
	require.NotEqual(t, "APPROVED", f.status(away), "not by whoever asked")
	deputy := f.user("deputy", f.company, "approvals.inbox")
	delegate(deputy)
	f.refresh("full")
	f.decide(f.signIn("deputy"), request, "approve")
	require.Equal(t, "APPROVED", f.status(away), "but by somebody else")
	f.exec(`UPDATE approval_delegations SET is_active=FALSE WHERE delegator_id=$1`, carl)

	// The requester does not choose who decides, though they manage the policies.
	f.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, only) // nobody can ask when nobody can answer
	own := f.order()
	f.submit(own)
	request = f.request(own)
	require.NotZero(t, request)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, only)
	_, page := f.buyerClient.tell("/approvals/policies", url.Values{"request_id": {fmt.Sprint(request)}, "stand_in": {fmt.Sprint(carl)}, "reason": {"x"}})
	for range 6 {
		page += f.see(f.buyerClient, "/approvals/policies")
	}
	require.Contains(t, page, "somebody else has to name who decides it")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM approval_stand_ins WHERE request_id=$1`, request))
	// Somebody who was asked before, and whose question is still open, can be named.
	f.exec(`INSERT INTO approval_assignments(request_id,policy_step_id,step_order,approver_id,status) SELECT request_id,policy_step_id,step_order,$2,'PENDING' FROM approval_assignments WHERE request_id=$1 LIMIT 1`, request, carl)
	require.Contains(t, name(carl, "x"), "waits for their decision now")

	// Two do not let each other in, where a step needs two approvals.
	f.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, only)
	second := f.role()
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, only, *second)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, f.company, only, *second)
	twin := f.approver("twin", f.company, *second)
	f.policy(false, 2, nil, second)
	twice := f.order()
	f.submit(twice)
	request = f.request(twice)
	require.NotZero(t, request)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=ANY($1)`, []int64{only, twin})
	dora := f.user("dora", f.company, "approvals.inbox", "approvals.policy.admin")
	require.Contains(t, name(dora, "x"), "waits for their decision now")
	doras := f.signIn("dora")
	f.decide(doras, request, "approve")
	require.NotEqual(t, "APPROVED", f.status(twice), "one of two")
	_, page = doras.tell("/approvals/policies", url.Values{"request_id": {fmt.Sprint(request)}, "stand_in": {fmt.Sprint(boss)}, "reason": {"x"}})
	for range 6 {
		page += f.see(doras, "/approvals/policies")
	}
	require.Contains(t, page, "Choose somebody else")
	require.Contains(t, name(carl, "x"), "waits for their decision now")
	f.decide(f.signIn("carl"), request, "approve")
	require.Equal(t, "APPROVED", f.status(twice))
	f.policy(false, 1, &only, nil)

	// In another company nobody learns of it.
	f.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, only)
	last := f.order()
	f.submit(last)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, only)
	f.user("foreign", f.other, "approvals.inbox", "approvals.policy.admin")
	foreign := f.signIn("foreign")
	require.NotContains(t, f.see(foreign, "/approvals/policies"), fmt.Sprintf("PO #%d", last))
	request = f.request(last)
	require.NotZero(t, request)
	foreign.tell("/approvals/policies", url.Values{"request_id": {fmt.Sprint(request)}, "stand_in": {fmt.Sprint(carl)}, "reason": {"x"}})
	require.Zero(t, f.id(`SELECT COUNT(*) FROM approval_stand_ins WHERE request_id=$1`, request))
}

func (f *approvalSuite) see(c *sweepClient, path string) string {
	return c.do("GET", path, nil, nil).Body.String()
}
