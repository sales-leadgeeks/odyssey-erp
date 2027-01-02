//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
)

// newTaxYear is a company that pays with Odyssey from a month of 2026 on, with rules for the tax of the
// year.
func newTaxYear(t *testing.T, since time.Month) *payrollSuite {
	f := newPayrollSuite(t)
	f.pay = time.Date(2026, since+1, 0, 0, 0, 0, 0, time.UTC)
	f.books(f.pay)
	f.setUp()
	f.user("second", f.company, "payroll.policy.admin")
	f.annualRule("500000")
	return f
}

// draft calculates the payroll of a month, on its last day.
func (f *payrollSuite) draft(month time.Month) (run int64, path string) {
	f.t.Helper()
	from := time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)
	until := from.AddDate(0, 1, -1).Format(time.DateOnly)
	id := f.id(`SELECT COALESCE(MAX(id),0) FROM payroll_periods WHERE company_id=$1 AND code=$2`, f.company, from.Format("2006-01"))
	if id == 0 {
		return f.draftOf(f.period(from.Format("2006-01"), from.Format(time.DateOnly), until, until))
	}
	return f.draftOf(fmt.Sprint(id))
}

func (f *payrollSuite) draftOf(period string) (int64, string) {
	f.t.Helper()
	f.press("/payroll", url.Values{"period_id": {period}})
	return f.run()
}

func (f *payrollSuite) see(path string) string {
	return f.c.do(http.MethodGet, path, nil, nil).Body.String()
}

func (f *payrollSuite) approve(run int64) {
	f.t.Helper()
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	require.Equal(f.t, "POSTED", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
}

func (f *payrollSuite) lines(run int64, number string) int64 {
	return f.id(`SELECT COUNT(*) FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$1 AND e.employee_number=$2`, run, number)
}

func opening(number, months, gross, pension, withheld string) url.Values {
	return url.Values{"year": {"2026"}, "employee": {number}, "months": {months}, "gross": {gross}, "pension": {pension}, "withheld": {withheld}, "opening_source": {"x"}}
}

// TestSomebodyWhoseYearWasSettledComesBack: the year of a leaver is settled when they leave, and once more
// at its end if they return, also when a month in between was not paid.
func TestSomebodyWhoseYearWasSettledComesBack(t *testing.T) {
	f := newTaxYear(t, time.October)
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", october, 8_000_000)
	budi := f.employee("E2", "Budi", october, 8_000_000)
	cici := f.employee("E3", "Cici", october, 8_000_000)
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-10-15' WHERE id=ANY($1)`, []int64{budi, cici})
	f.draft(time.October)
	f.post()
	f.refused("/payroll/tax/openings", opening("E2", "1", "0", "0", "0"), "was settled in a payroll that was submitted")
	f.draft(time.November)
	f.post()

	// Budi is back since the 26th, which was too late for the payroll of November.
	f.exec(`UPDATE hr_employees SET termination_date=NULL WHERE id=$1`, budi)
	f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,status,employment_type,valid_from,valid_to) VALUES($1,$2,'ACTIVE','PERMANENT','2026-10-01','2026-10-15'),($1,$2,'INACTIVE','PERMANENT','2026-10-16','2026-11-25'),($1,$2,'ACTIVE','PERMANENT','2026-11-26',NULL)`, f.company, budi)
	run, path := f.draft(time.December)
	f.refused(path+"/calculate", nil, "Budi (tax figures of 1 months of this year are missing")
	f.press("/payroll/tax/openings", opening("E2", "1", "0", "0", "0"))
	f.press(path+"/calculate", nil)
	require.Equal(t, "8000000 0 0 0 8000000 320000 0 0 7680000", f.pays(run, "E2"))
	f.post()
	f.refused("/payroll/tax/openings", opening("E2", "2", "0", "0", "0"), "was settled in a payroll that was submitted")
	f.refused("/payroll/tax/openings", opening("E3", "2", "0", "0", "0"), "was settled in a payroll that was submitted")
}

// TestTwoPaydaysAMonth: the monthly rate is that of the whole month, whatever it is paid in, and tax that is
// more than the pay does not stop anybody.
func TestTwoPaydaysAMonth(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.press(fmt.Sprintf("/payroll/settings/periods/%d/remove", f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)), nil)
	f.employee("E1", "Ayu", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), 10_000_000)
	a := f.period("11a", "2026-11-01", "2026-11-15", "2026-11-15")
	b := f.period("11b", "2026-11-16", "2026-11-30", "2026-11-30")
	run, path := f.draftOf(a)
	require.Equal(t, "10000000 0 0 0 10000000 400000 262100 0 9337900", f.pays(run, "E1"), "10,484,000 at 2.5%")
	_, later := f.draftOf(b)
	f.refused(later+"/calculate", nil, "Ayu (the payroll of period 11a is not posted yet)")
	f.press(path+"/submit", f.figures(path))
	f.approve(run)
	f.press(later+"/calculate", nil)
	second, _ := f.run()
	require.Equal(t, "10000000 0 0 0 10000000 400000 1625020 0 7974980", f.pays(second, "E1"), "20,968,000 at 9% are 1,887,120")
	f.press(later+"/submit", f.figures(later))
	f.approve(second)

	// Budi had 300,000,000 before, without tax. What he owes is more than what he gets in December.
	f.employee("E2", "Budi", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 5_000_000)
	f.press("/payroll/tax/openings", opening("E2", "0", "300000000", "0", "0"))
	last, path := f.draft(time.December)
	require.Equal(t, "10000000 0 0 0 10000000 400000 -1887120 0 11487120", f.pays(last, "E1"), "Ayu earned less than what is free of tax")
	// 305,242,000 less 500,000, 150,000 and 54,000,000 owe 3,000,000 and 15% of 190,592,000.
	require.Equal(t, "5000000 0 0 0 5000000 200000 4800000 0 0", f.pays(last, "E2"))
	require.Regexp(t, `(?s)Their tax is more than their pay.*Budi · Rp 26788800`, f.see(path))
	f.post()
	require.Contains(t, f.see("/payroll/tax?year=2026"), "withheld too little")
}

// taxed is a component of a bonus, which is taxed.
func (f *payrollSuite) taxed() int64 {
	f.press("/payroll/settings/components", url.Values{"code": {"BONUS"}, "name": {"Bonus"}, "kind": {"EARNING"}, "taxable": {"true"}})
	return f.id(`SELECT id FROM payroll_components WHERE company_id=$1 AND code='BONUS' AND taxable`, f.company)
}

// TestALeaverIsRefundedOnce, also when two payrolls wait for approval at the same time.
func TestALeaverIsRefundedOnce(t *testing.T) {
	f := newTaxYear(t, time.March)
	march := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", march, 8_000_000)
	cici := f.employee("E3", "Cici", march, 8_000_000)
	for m := time.March; m <= time.May; m++ {
		f.draft(m)
		f.post()
	}
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-05-20' WHERE id=$1`, cici)
	june, juneAt := f.draft(time.June)
	require.Equal(t, "0 0 0 0 0 0 -377424 0 377424", f.pays(june, "E3"))
	july, julyAt := f.draft(time.July)
	require.Equal(t, "0 0 0 0 0 0 -377424 0 377424", f.pays(july, "E3"), "June may never be submitted")
	f.press(juneAt+"/submit", f.figures(juneAt))
	f.refused(julyAt+"/submit", f.figures(julyAt), "The figures were calculated again and have changed")
	f.press(julyAt+"/calculate", nil)
	require.Zero(t, f.lines(july, "E3"))
	f.press(julyAt+"/submit", f.figures(julyAt))
	f.approve(june)
	f.approve(july)
	require.Equal(t, "0", f.text(`SELECT SUM(l.pph21)::bigint::text FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id WHERE r.status='POSTED' AND l.employee_id=$1`, cici))
}

// TestPartOfAMonth: days that were not worked are an addition below zero, which is not taxed. A deduction
// is.
func TestPartOfAMonth(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.employee("E1", "Ayu", time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), 30_000_000)
	run, path := f.draft(time.October)
	form := url.Values{"employee": {"E1"}, "component_id": {fmt.Sprint(f.taxed())}, "amount": {"-20000000"}, "reason": {"masuk tanggal 20"}}
	f.press(path+"/adjustments", form)
	f.press(path+"/calculate", nil)
	// 10,000,000 with 840,000... from the employer: the rate of what was earned, not of 30,000,000.
	require.Equal(t, "10000000", f.text(`SELECT gross::bigint::text FROM payroll_run_lines WHERE run_id=$1`, run))
	require.Equal(t, "10000000", f.text(`SELECT ((breakdown->>'TaxableGross')::bigint-(SELECT SUM((c->>'Employer')::bigint) FROM jsonb_array_elements(breakdown->'Contributions') c WHERE (c->>'EmployerTaxable')::boolean))::text FROM payroll_run_lines WHERE run_id=$1`, run))
	_, coop := f.components()
	form.Set("component_id", fmt.Sprint(coop))
	f.refused(path+"/adjustments", form, "above zero")
	form.Set("component_id", fmt.Sprint(f.id(`SELECT id FROM payroll_components WHERE company_id=$1 AND code='BONUS'`, f.company)))
	form.Set("amount", "-10000001")
	f.press(path+"/adjustments", form)
	f.refused(path+"/calculate", nil, "Ayu (the deductions exceed the pay after tax)")
	f.press(fmt.Sprintf("%s/adjustments/%d/remove", path, f.id(`SELECT MAX(id) FROM payroll_adjustments`)), nil)
	f.press(path+"/calculate", nil)
	f.post()
	require.Equal(t, f.text(`SELECT SUM(gross)::bigint::text FROM payroll_run_lines WHERE run_id=$1`, run),
		f.text(`SELECT SUM(l.debit-l.credit)::bigint::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2`, f.company, f.accounts["SALARY"]), "the expense is what was earned")
}

// TestNobodyIsForgottenInDecember: who is on leave or without a salary at the end of the year gets back what
// was withheld too much, and who cannot be settled is named, then and in the next year.
func TestNobodyIsForgottenInDecember(t *testing.T) {
	f := newTaxYear(t, time.October)
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", october, 8_000_000)
	budi := f.employee("E2", "Budi", october, 8_000_000)
	cici := f.employee("E3", "Cici", october, 8_000_000)
	f.draft(time.October)
	f.post()
	f.exec(`UPDATE hr_employees SET status='INACTIVE' WHERE id=$1`, budi)
	f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,status,employment_type,valid_from,valid_to) VALUES($1,$2,'ACTIVE','PERMANENT','2026-10-01','2026-10-31'),($1,$2,'INACTIVE','PERMANENT','2026-11-01',NULL)`, f.company, budi)
	f.exec(`UPDATE payroll_compensation_assignments SET effective_to=DATE '2026-10-31' WHERE employee_id=$1`, cici)
	november, _ := f.draft(time.November)
	require.Zero(t, f.lines(november, "E2"), "Budi can still come back")
	f.post()

	run, path := f.draft(time.December)
	require.Equal(t, "0 0 0 0 0 0 -125808 0 125808", f.pays(run, "E2"))
	require.Regexp(t, `(?s)Not paid by this run, but given back.*Budi.*is not settled with this payroll.*Cici`, f.see(path))
	f.press("/payroll/tax/openings", opening("E3", "1", "0", "0", "0"))
	f.press(path+"/calculate", nil)
	require.Equal(t, "0 0 0 0 0 0 -125808 0 125808", f.pays(run, "E3"))
	f.press(fmt.Sprintf("/payroll/tax/openings/%d/remove", cici), url.Values{"year": {"2026"}})
	f.press(path+"/calculate", nil)
	f.post()

	// Nobody did anything about Cici.
	january := f.period("2027-01", "2027-01-01", "2027-01-31", "2027-01-31")
	_, path = f.draftOf(january)
	require.Regexp(t, `(?s)The tax of last year was never settled, for this many employees:</strong> <span>1</span>.*/payroll/tax\?year=2026`, f.see(path))
}

// TestAnApprovedPayrollThatCannotBePosted goes back to its maker, so that nothing waits for it for ever.
func TestAnApprovedPayrollThatCannotBePosted(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.employee("E1", "Ayu", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), 8_000_000)
	run, path := f.draft(time.October)
	f.press(path+"/submit", f.figures(path))
	f.refused(path+"/draft", url.Values{"draft_reason": {"x"}}, "")
	f.exec(`DELETE FROM payroll_account_mappings WHERE company_id=$1`, f.company)
	f.decide(f.boss, f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run), "approve")
	require.Equal(t, "APPROVAL", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
	require.Contains(t, f.see(path), "It will never be posted")
	f.refused(path+"/draft", nil, "")
	f.press(path+"/draft", url.Values{"draft_reason": {"buku sudah ditutup"}})
	require.Equal(t, "DRAFT", f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run))
	require.Contains(t, f.see(path), "buku sudah ditutup")
	period := fmt.Sprint(f.id(`SELECT period_id FROM payroll_runs WHERE id=$1`, run))
	f.press("/payroll/settings/periods/"+period+"/elsewhere", url.Values{"elsewhere_reason": {"dibayar di luar"}})
}

// TestWhatWasSettledByHandCounts: somebody got tax back in cash, returned, and gets only the rest back.
// Opening figures are for exactly the months that were not paid here, and a period that was let go does
// not come back after the year was settled.
func TestWhatWasSettledByHandCounts(t *testing.T) {
	f := newTaxYear(t, time.October)
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), 8_000_000)
	cici := f.employee("E3", "Cici", october, 8_000_000)
	f.draft(time.October)
	f.post()
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-10-31' WHERE id=$1`, cici)
	form := url.Values{"year": {"2026"}, "settled_reason": {"tunai"}, "returned": {"125808"}}
	f.press(fmt.Sprintf("/payroll/tax/settled/%d", cici), form)
	f.exec(`UPDATE hr_employees SET termination_date=NULL WHERE id=$1`, cici)
	november := f.period("2026-11", "2026-11-01", "2026-11-30", "2026-11-30")
	f.press("/payroll/settings/periods/"+november+"/elsewhere", url.Values{"elsewhere_reason": {"x"}})

	run, path := f.draft(time.December)
	f.press("/payroll/tax/openings", opening("E3", "1", "0", "0", "0"))
	f.press("/payroll/tax/openings", opening("E1", "11", "92259200", "2640000", "1383888"))
	f.refused(path+"/calculate", nil, "Ayu (the opening figures of the tax are for more months than were not paid here)")
	f.press("/payroll/tax/openings", opening("E1", "10", "83872000", "2400000", "1258080"))
	f.press(path+"/calculate", nil)
	require.Equal(t, "8000000 0 0 0 8000000 320000 0 0 7680000", f.pays(run, "E3"), "nothing is left to give back")
	f.post()

	f.press("/payroll/settings/periods/"+november+"/reopen", nil)
	_, path = f.draftOf(november)
	f.refused(path+"/calculate", nil, "the later period 2026-12 was submitted without this payroll")

	// Rules that somebody approved stay, also while no payroll has used them.
	f.annualRule("400000")
	f.refused(fmt.Sprintf("/payroll/settings/annual-rules/%d/delete", f.id(`SELECT MAX(id) FROM payroll_annual_tax_rules WHERE company_id=$1`, f.company)), nil, "These rules were approved")
}

// TestAMonthWithoutAPayday: salaries come on the first, and once a day earlier because of a holiday. The
// month without one is not missing.
func TestAMonthWithoutAPayday(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.press(fmt.Sprintf("/payroll/settings/periods/%d/remove", f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)), nil)
	f.employee("E1", "Ayu", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), 8_000_000)
	for _, p := range [][4]string{{"08", "2026-08-01", "2026-08-31", "2026-09-01"}, {"09", "2026-09-01", "2026-09-30", "2026-09-30"}, {"10", "2026-10-01", "2026-10-31", "2026-11-01"}} {
		f.draftOf(f.period(p[0], p[1], p[2], p[3]))
		f.post()
	}
	run, _ := f.draftOf(f.period("11", "2026-11-01", "2026-11-30", "2026-12-01"))
	require.Contains(t, f.pays(run, "E1"), "8000000 0 0 0 8000000 320000 -")
	// Weekly periods are no reason to overlook a month: that of September has other days.
	f.exec(`UPDATE payroll_periods SET starts_on='2026-09-15' WHERE company_id=$1 AND code='09'`, f.company)
	_, path := f.run()
	f.refused(path+"/calculate", nil, "Ayu (tax figures of 1 months")
}

// TestTheLastPaydayOfAYearIsNeverStuck: with two paydays a month, the second can ask for a month that the
// first did not. It can still be entered then, and somebody who returned until a day that is known already
// is no different.
func TestTheLastPaydayOfAYearIsNeverStuck(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.press(fmt.Sprintf("/payroll/settings/periods/%d/remove", f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)), nil)
	f.employee("E1", "Budi", time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), 4_000_000)
	parts := []string{f.period("11a", "2026-11-01", "2026-11-15", "2026-11-15"), f.period("11b", "2026-11-16", "2026-11-30", "2026-11-30"), f.period("12a", "2026-12-01", "2026-12-15", "2026-12-15"), f.period("12b", "2026-12-16", "2026-12-31", "2026-12-31")}
	for _, part := range parts[:3] {
		f.draftOf(part)
		f.post()
	}
	run, path := f.draftOf(parts[3])
	f.refused(path+"/calculate", nil, "Budi (tax figures of 1 months of this year are missing")
	f.press("/payroll/tax/openings", opening("E1", "1", "1500000", "0", "0"))
	f.press(path+"/calculate", nil)
	f.post()
	f.refused("/payroll/tax/openings", opening("E1", "1", "0", "0", "0"), "was settled in a payroll that was submitted")

	// The first part goes only after the second, and takes the same figures.
	first := fmt.Sprintf("/payroll/%d", run-1)
	f.refused(first+"/reverse", url.Values{"reverse_reason": {"x"}}, "A later payroll calculated PPh 21 with this one")
	f.press(path+"/reverse", url.Values{"reverse_reason": {"x"}})
	f.press(first+"/reverse", url.Values{"reverse_reason": {"x"}})
	for _, part := range parts[2:] {
		f.draftOf(part)
		f.post()
	}
	// In November nothing was settled, but the second part has the tax of the first.
	f.refused(fmt.Sprintf("/payroll/%d/reverse", run-3), url.Values{"reverse_reason": {"x"}}, "A later payroll calculated PPh 21 with this one")
}

// TestTwoPeriodsOnOnePayday are reversed the later one first, as on two days. A year is shown as settled
// only with the figures that settled it.
func TestTwoPeriodsOnOnePayday(t *testing.T) {
	f := newTaxYear(t, time.October)
	f.press(fmt.Sprintf("/payroll/settings/periods/%d/remove", f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company)), nil)
	f.employee("E1", "Budi", time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), 4_000_000)
	f.draftOf(f.period("12a", "2026-12-01", "2026-12-15", "2026-12-31"))
	first := f.post()
	second := f.period("12b", "2026-12-16", "2026-12-31", "2026-12-31")
	f.press("/payroll/tax/openings", opening("E1", "1", "1500000", "0", "0"))
	require.Regexp(t, `(?s)Budi.*(Running|Not settled)<`, f.see("/payroll/tax?year=2026"), "these figures are not those of the first")
	f.draftOf(second)
	last := f.post()
	require.Regexp(t, `(?s)Budi.*Settled`, f.see("/payroll/tax?year=2026"))
	f.refused(fmt.Sprintf("/payroll/%d/reverse", first), url.Values{"reverse_reason": {"x"}}, "A later payroll calculated PPh 21 with this one")
	f.press(fmt.Sprintf("/payroll/%d/reverse", last), url.Values{"reverse_reason": {"x"}})
	f.press(fmt.Sprintf("/payroll/%d/reverse", first), url.Values{"reverse_reason": {"x"}})
}

// TestALastDayThatIsKnownAlready: somebody who was settled comes back until the end of the year.
func TestALastDayThatIsKnownAlready(t *testing.T) {
	f := newTaxYear(t, time.October)
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", october, 8_000_000)
	budi := f.employee("E2", "Budi", october, 8_000_000)
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-10-15' WHERE id=$1`, budi)
	f.draft(time.October)
	f.post()
	f.draft(time.November)
	f.post()
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-12-31' WHERE id=$1`, budi)
	f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,status,employment_type,valid_from,valid_to) VALUES($1,$2,'ACTIVE','PERMANENT','2026-10-01','2026-10-15'),($1,$2,'INACTIVE','PERMANENT','2026-10-16','2026-11-25'),($1,$2,'ACTIVE','CONTRACT','2026-11-26',NULL)`, f.company, budi)
	_, path := f.draft(time.December)
	f.refused(path+"/calculate", nil, "Budi (tax figures of 1 months of this year are missing")
	f.press("/payroll/tax/openings", opening("E2", "1", "0", "0", "0"))
	f.press(path+"/calculate", nil)
	f.post()
}

// TestSettledByHandAndBack: what was settled by hand holds until somebody is paid again. Whoever leaves once
// more, or is on leave at the end of the year, is settled for what came after it.
func TestSettledByHandAndBack(t *testing.T) {
	f := newTaxYear(t, time.July)
	july := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	f.employee("E1", "Ayu", july, 8_000_000)
	cici := f.employee("E3", "Cici", july, 8_000_000)
	dewi := f.employee("E4", "Dewi", july, 8_000_000)
	f.draft(time.July)
	f.post()
	for _, id := range []int64{cici, dewi} {
		f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-07-31' WHERE id=$1`, id)
		f.press(fmt.Sprintf("/payroll/tax/settled/%d", id), url.Values{"year": {"2026"}, "settled_reason": {"tunai"}, "returned": {"125808"}})
	}
	run, _ := f.draft(time.August)
	require.Zero(t, f.lines(run, "E3"), "settled by hand")
	f.exec(`UPDATE hr_employees SET termination_date=NULL WHERE id=ANY($1)`, []int64{cici, dewi})
	f.press(fmt.Sprintf("/payroll/%d/calculate", run), nil)
	f.post()
	f.draft(time.September)
	f.post()
	require.NotContains(t, f.see("/payroll/tax?year=2026"), "Settled elsewhere</span>")

	// She got less by hand than somebody typed. That can be corrected although she works here again.
	paid := func(amount string) url.Values { return url.Values{"year": {"2026"}, "returned": {amount}} }
	settled := fmt.Sprintf("/payroll/tax/settled/%d", cici)
	withheld := func() string {
		years, err := payroll.NewRepository(f.pool).TaxYears(t.Context(), f.company, 2026)
		require.NoError(t, err)
		for _, y := range years {
			if y.Number == "E3" {
				return fmt.Sprint(y.Withheld, " ", y.Elsewhere)
			}
		}
		return ""
	}
	f.press(settled, paid("25808"))
	require.Equal(t, "351616 ", withheld())
	require.Contains(t, f.see("/payroll/tax?year=2026"), "Correct the amount")
	f.press(settled, paid("125808"))
	f.refused(fmt.Sprintf("/payroll/tax/settled/%d", f.id(`SELECT id FROM hr_employees WHERE company_id=$1 AND employee_number='E1'`, f.company)), paid("1"), "Say how the tax was settled")

	// Cici has left once more, which is recorded late. Dewi goes on leave.
	f.exec(`UPDATE hr_employees SET termination_date=DATE '2026-09-20' WHERE id=$1`, cici)
	f.press(settled, url.Values{"year": {"2026"}, "settled_reason": {"tunai lagi"}, "returned": {"377424"}})
	require.Equal(t, "0 tunai lagi", withheld())
	f.press(settled, paid("125808")) // not after all
	require.Equal(t, "251616 ", withheld())
	run, _ = f.draft(time.October)
	require.Equal(t, "0 0 0 0 0 0 -251616 0 251616", f.pays(run, "E3"), "of August and September only")
	f.post()
	f.exec(`UPDATE hr_employees SET status='INACTIVE' WHERE id=$1`, dewi)
	f.exec(`INSERT INTO hr_employee_job_history(company_id,employee_id,status,employment_type,valid_from,valid_to) VALUES($1,$2,'ACTIVE','PERMANENT','2026-07-01','2026-10-31'),($1,$2,'INACTIVE','PERMANENT','2026-11-01',NULL)`, f.company, dewi)
	f.draft(time.November)
	f.post()
	run, _ = f.draft(time.December)
	require.Equal(t, "0 0 0 0 0 0 -377424 0 377424", f.pays(run, "E4"), "of August to October")
}

// TestPayrollOfTheCoreProfile has only its list, which says where the rest is.
func TestPayrollOfTheCoreProfile(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	_, c := f.everything("paymaster", company)
	page := c.do(http.MethodGet, "/payroll", nil, nil)
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), "are part of the profiles v0.11-finance and full")
	require.NotContains(t, page.Body.String(), "/payroll/settings")
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, "/payroll/settings", nil, nil).Code)
}
