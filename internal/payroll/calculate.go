package payroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// payrollEligibleEmployeeSQL selects the employees a payroll run covers for
// period p: active staff, plus leavers whose termination date is on or after
// the period start (their final period), but nobody who was hired after its end.
// A rehired employee has termination_date cleared by RecordJobChange, so they are
// covered again.
const payrollEligibleEmployeeSQL = `(e.termination_date IS NULL OR e.termination_date >= p.starts_on) AND (e.status='ACTIVE' OR e.termination_date IS NOT NULL) AND e.hire_date <= p.ends_on`

// salaryOfPeriod is what employee e is paid for period p: the terms that hold on its pay day, or on
// its last day if it is paid afterwards. A raise from January is not for December.
const salaryOfPeriod = `(SELECT * FROM payroll_compensation_assignments ca WHERE ca.employee_id=e.id AND ca.effective_from<=LEAST(p.pay_date,p.ends_on) AND (ca.effective_to IS NULL OR ca.effective_to>=LEAST(p.pay_date,p.ends_on)) ORDER BY ca.effective_from DESC LIMIT 1)`

// bankOnPayDay is where the money of employee e goes on the pay day of period p: the latest account,
// also of somebody who has left since.
const bankOnPayDay = `(SELECT ca.bank_code,ca.bank_account_number,ca.bank_account_name FROM payroll_compensation_assignments ca WHERE ca.employee_id=e.id AND ca.effective_from<=p.pay_date ORDER BY ca.effective_from DESC LIMIT 1)`

// overtimeOfPeriod is the approved overtime of employee e in period p, day by day.
const overtimeOfPeriod = `(SELECT o.worked_on,o.minutes FROM payroll_overtime o WHERE o.employee_id=e.id AND o.period_id=p.id AND o.approved_by IS NOT NULL
	UNION ALL SELECT h.worked_on,h.minutes FROM hr_overtime_requests h WHERE h.employee_id=e.id AND h.status='APPROVED' AND h.worked_on BETWEEN p.starts_on AND p.ends_on)`

// RestDay is SQL that says whether day x.worked_on is a holiday of the company of employee e, or a rest day of their
// shift. Without a shift they work from Monday to Friday, as schedule.DefaultWorkDays has it.
const RestDay = `(EXISTS (SELECT 1 FROM hr_holidays rest WHERE rest.company_id=e.company_id AND rest.holiday_date=x.worked_on) OR NOT EXTRACT(ISODOW FROM x.worked_on)::smallint=ANY(COALESCE((SELECT works.work_days FROM hr_employee_shifts turn JOIN hr_shifts works ON works.id=turn.shift_id
	WHERE turn.employee_id=e.id AND turn.valid_from<=x.worked_on AND (turn.valid_to IS NULL OR turn.valid_to>=x.worked_on) ORDER BY turn.valid_from DESC LIMIT 1),'{1,2,3,4,5}')))`

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// versions returns the rules that hold for a company on a pay day.
func versions(ctx context.Context, q rowQuerier, companyID int64, payDate time.Time) (tax, bpjs, policy int64, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM payroll_rule_versions WHERE rule_type='TAX' AND reviewed_at IS NOT NULL AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to>=$2::date) ORDER BY effective_from DESC LIMIT 1),0),
		COALESCE((SELECT id FROM payroll_rule_versions WHERE rule_type='BPJS' AND reviewed_at IS NOT NULL AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to>=$2::date) ORDER BY effective_from DESC LIMIT 1),0),
		COALESCE((SELECT id FROM payroll_company_policies WHERE company_id=$1 AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to>=$2::date) ORDER BY effective_from DESC LIMIT 1),0)`, companyID, payDate).Scan(&tax, &bpjs, &policy)
	switch {
	case err != nil:
	case tax == 0 || bpjs == 0:
		err = ErrNoRules
	case policy == 0:
		err = ErrNoPolicy
	}
	return tax, bpjs, policy, err
}

// Calculate computes a draft again from what holds now.
func (r *Repository) Calculate(ctx context.Context, companyID, runID int64) (Run, error) {
	if err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error { return calculate(ctx, tx, companyID, runID) }); err != nil {
		return Run{}, err
	}
	return r.GetRun(ctx, companyID, runID)
}

// lockDraft locks a run, its period and the settings of its company, so that nobody changes what goes
// into it meanwhile.
func lockDraft(ctx context.Context, tx pgx.Tx, companyID, runID int64) error {
	var status string
	var open bool
	err := tx.QueryRow(ctx, `SELECT r.status,p.status='OPEN' FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.id=$1 AND r.company_id=$2 FOR UPDATE OF r,p`, runID, companyID).Scan(&status, &open)
	switch {
	case err != nil:
	case status != StatusDraft:
		err = ErrInvalidState
	case !open:
		err = ErrPeriodDone
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR SHARE`, companyID)
	return err
}

// Figures identifies what the lines of a run say, for whoever submits it.
func (r *Repository) Figures(ctx context.Context, runID int64) (string, error) {
	return figures(ctx, r.pool, runID)
}

// figures identifies what a run says; it is empty while there is nothing.
func figures(ctx context.Context, q rowQuerier, runID int64) (sum string, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE(MD5(STRING_AGG(employee_id||':'||COALESCE(department_id,0)||breakdown::text,',' ORDER BY employee_id)),'') FROM payroll_run_lines WHERE run_id=$1`, runID).Scan(&sum)
	return sum, err
}

type draftRow struct {
	EmployeeID     int64
	Name           string
	DepartmentID   *int64
	AssignmentID   int64
	Base           Money
	PTKP           string
	Health         bool
	Employment     bool
	OvertimeDays   []int64
	RestDays       []int64
	THR            Money
	AttendanceDays int64
	LeaveDays      string
	Leaves         bool // nothing is paid after this period
}

type draftItem struct {
	EmployeeID, ComponentID int64
	Code, Name, Kind        string
	Taxable, BPJSBase       bool
	Amount                  Money
	OneOff                  bool
	Religious               bool
}

// calculate replaces the lines of a draft. Posted runs cannot enter it, so their
// component breakdown remains immutable. Every statement sees what is committed when it
// starts, so that a change which held the period before is counted.
func calculate(ctx context.Context, tx pgx.Tx, companyID, runID int64) error {
	if err := lockDraft(ctx, tx, companyID, runID); err != nil {
		return err
	}
	run, err := getRun(ctx, tx, companyID, runID)
	if err != nil {
		return err
	}
	if run.TaxRuleVersionID, run.BPJSRuleVersionID, run.PolicyID, err = versions(ctx, tx, run.CompanyID, run.PayDate); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE payroll_runs SET tax_rule_version_id=$2,bpjs_rule_version_id=$3,company_policy_id=$4,updated_at=NOW() WHERE id=$1`, runID, run.TaxRuleVersionID, run.BPJSRuleVersionID, run.PolicyID); err != nil {
		return err
	}
	rules, policy, err := loadRules(ctx, tx, run)
	if err != nil {
		return err
	}
	if err := clearLines(ctx, tx, runID); err != nil {
		return err
	}
	// Read every row and close the cursor before issuing any other statement:
	// a pgx connection cannot run Exec while a result set is still open
	// ("conn busy").
	rows, err := tx.Query(ctx, `SELECT e.id,e.name,COALESCE(jh.department_id,e.department_id),c.id,c.base_salary::bigint,c.ptkp_code,c.bpjs_health,c.bpjs_employment,
		COALESCE(o.days,'{}'),COALESCE(o.rest_days,'{}'),
		COALESCE((SELECT amount FROM payroll_thr t WHERE t.employee_id=e.id AND t.period_id=p.id),0)::bigint,
		COALESCE((SELECT COUNT(*) FROM hr_attendance a WHERE a.employee_id=e.id AND a.attendance_date BETWEEN p.starts_on AND p.ends_on AND a.status='PRESENT'),0)::bigint,
		COALESCE((SELECT SUM(lr.days) FROM hr_leave_requests lr WHERE lr.employee_id=e.id AND lr.status='APPROVED' AND lr.start_date<=p.ends_on AND lr.end_date>=p.starts_on),0)::numeric::text,
		COALESCE(e.termination_date<=p.ends_on,FALSE)
	FROM payroll_runs pr JOIN payroll_periods p ON p.id=pr.period_id JOIN hr_employees e ON e.company_id=pr.company_id AND `+payrollEligibleEmployeeSQL+`
	LEFT JOIN LATERAL (SELECT department_id FROM hr_employee_job_history jh WHERE jh.employee_id=e.id AND jh.valid_from<=LEAST(p.pay_date,p.ends_on) AND (jh.valid_to IS NULL OR jh.valid_to>=LEAST(p.pay_date,p.ends_on)) ORDER BY jh.valid_from DESC LIMIT 1) jh ON TRUE
	JOIN LATERAL `+salaryOfPeriod+` c ON TRUE
	CROSS JOIN LATERAL (SELECT ARRAY_AGG(d.minutes ORDER BY d.worked_on) FILTER (WHERE NOT d.rest) AS days,ARRAY_AGG(d.minutes ORDER BY d.worked_on) FILTER (WHERE d.rest) AS rest_days
		FROM (SELECT x.worked_on,SUM(x.minutes)::bigint AS minutes,`+RestDay+` AS rest FROM `+overtimeOfPeriod+` x GROUP BY x.worked_on) d) o
	WHERE pr.id=$1 ORDER BY e.id`, runID)
	if err != nil {
		return err
	}
	drafts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[draftRow])
	if err != nil {
		return err
	}
	if len(drafts) == 0 {
		return ErrNobody
	}
	items, err := draftItems(ctx, tx, runID)
	if err != nil {
		return err
	}
	var last, everybody []int64
	paid := map[int64]bool{}
	for _, d := range drafts {
		everybody, paid[d.EmployeeID] = append(everybody, d.EmployeeID), true
		if lastTaxPeriod(d, run.PayDate) {
			last = append(last, d.EmployeeID)
		}
	}
	others, err := otherRuns(ctx, tx, run, everybody)
	if err != nil {
		return err
	}
	month, err := monthSoFar(ctx, tx, run)
	if err != nil {
		return err
	}
	annual, err := loadAnnual(ctx, tx, run, last, true)
	if err != nil {
		return err
	}
	var problems PeopleError
	var lines lineBatch
	for _, d := range drafts {
		var result Result
		err := inTheWay(others[d.EmployeeID], annual[d.EmployeeID] != nil)
		if err == nil {
			result, err = payOf(d, items[d.EmployeeID], month[d.EmployeeID], annual[d.EmployeeID], rules, policy)
		}
		var around *RunError
		var gap *MonthsError
		if errors.As(err, &around) || errors.As(err, &gap) || errors.Is(err, ErrMonthsTwice) || errors.Is(err, ErrNothingLeft) || errors.Is(err, ErrMissingRule) || errors.Is(err, ErrInvalidInput) {
			problems = append(problems, PersonProblem{Name: d.Name, Err: err})
			continue
		}
		if err != nil {
			return fmt.Errorf("employee %d: %w", d.EmployeeID, err)
		}
		if err := lines.add(runID, d.DepartmentID, result); err != nil {
			return err
		}
	}
	if err := settleOthers(ctx, tx, run, paid, rules, policy, &lines); err != nil {
		return err
	}
	if err := tx.SendBatch(ctx, &lines.batch).Close(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT DISTINCT e.name FROM payroll_runs r JOIN hr_employees e ON e.company_id=r.company_id WHERE r.id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l WHERE l.run_id=r.id AND l.employee_id=e.id)
		AND (EXISTS (SELECT 1 FROM payroll_adjustments a WHERE a.period_id=r.period_id AND a.employee_id=e.id) OR EXISTS (SELECT 1 FROM payroll_thr t WHERE t.period_id=r.period_id AND t.employee_id=e.id AND t.amount>0)) ORDER BY 1`, runID)
	if err != nil {
		return err
	}
	unpaid, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range unpaid {
		if !slices.ContainsFunc(problems, func(p PersonProblem) bool { return p.Name == name }) {
			problems = append(problems, PersonProblem{Name: name, Err: ErrNotPaid})
		}
	}
	if len(problems) > 0 {
		return problems
	}
	return nil
}

func clearLines(ctx context.Context, tx pgx.Tx, runID int64) error {
	if _, err := tx.Exec(ctx, `DELETE FROM payroll_run_deductions WHERE run_line_id IN (SELECT id FROM payroll_run_lines WHERE run_id=$1)`, runID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM payroll_run_lines WHERE run_id=$1`, runID)
	return err
}

// draftItems reads the additions and deductions of a run by employee.
func draftItems(ctx context.Context, tx pgx.Tx, runID int64) (map[int64][]draftItem, error) {
	rows, err := tx.Query(ctx, `SELECT e.id,pc.id,pc.code,pc.name,pc.kind,pc.taxable,pc.bpjs_base,ABS(x.amount)::bigint*(CASE WHEN x.amount<0 AND pc.kind='EARNING' THEN -1 ELSE 1 END),x.one_off,pc.religious
		FROM payroll_runs pr JOIN payroll_periods p ON p.id=pr.period_id JOIN hr_employees e ON e.company_id=pr.company_id
		JOIN LATERAL (
			SELECT rc.id,rc.component_id,rc.amount,FALSE AS one_off FROM payroll_recurring_components rc WHERE rc.assignment_id=(SELECT c.id FROM `+salaryOfPeriod+` c) AND rc.effective_from<=LEAST(p.pay_date,p.ends_on) AND (rc.effective_to IS NULL OR rc.effective_to>=LEAST(p.pay_date,p.ends_on))
			UNION ALL SELECT a.id,a.component_id,a.amount,TRUE FROM payroll_adjustments a WHERE a.employee_id=e.id AND a.period_id=p.id
		) x ON TRUE JOIN payroll_components pc ON pc.id=x.component_id AND pc.kind IN ('EARNING','DEDUCTION')
		WHERE pr.id=$1 ORDER BY e.id,x.one_off,pc.kind DESC,pc.code,x.id`, runID)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[draftItem])
	items := map[int64][]draftItem{}
	for _, item := range all {
		items[item.EmployeeID] = append(items[item.EmployeeID], item)
	}
	return items, err
}

func payOf(d draftRow, items []draftItem, month MonthSoFar, annual *AnnualBasis, rules Rules, policy Policy) (Result, error) {
	leaveDays, leaveDaysExact, err := normalizeLeaveDays(d.LeaveDays)
	if err != nil {
		return Result{}, err
	}
	in := Input{EmployeeID: d.EmployeeID, PTKPCode: d.PTKP, BaseSalary: d.Base, THR: d.THR, BPJSWage: d.Base, OvertimeDays: d.OvertimeDays, RestDays: d.RestDays,
		BPJSHealth: d.Health, BPJSEmployment: d.Employment, AttendanceDays: d.AttendanceDays, LeaveDays: leaveDays, LeaveDaysExact: leaveDaysExact, Month: month, Annual: annual}
	for _, item := range items {
		in.Items = append(in.Items, Item{ComponentID: item.ComponentID, Code: item.Code, Name: item.Name, Kind: item.Kind, OneOff: item.OneOff, Religious: item.Religious, Amount: item.Amount})
		if item.Kind == KindDeduction {
			in.OtherDeductions += item.Amount
			if item.Religious {
				in.Religious += item.Amount
			}
			continue
		}
		if item.OneOff {
			in.Adjustments += item.Amount
		} else {
			in.Allowances += item.Amount
			if item.BPJSBase {
				in.BPJSWage += item.Amount
			}
		}
		if !item.Taxable {
			in.NotTaxable += item.Amount
		}
	}
	return Calculate(in, rules, policy)
}

// lineBatch sends the lines of a run at once.
type lineBatch struct{ batch pgx.Batch }

const (
	insertLine = `INSERT INTO payroll_run_lines(run_id,employee_id,department_id,ptkp_code,ter_category,base_salary,allowances,overtime,thr,gross,employee_bpjs,employer_bpjs,pph21,other_deductions,net_pay,breakdown) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	// insertDeduction names the line by its employee, of whom a run has one.
	insertDeduction = `INSERT INTO payroll_run_deductions(run_line_id,component_id,code,name,amount) SELECT id,$3,$4,$5,$6 FROM payroll_run_lines WHERE run_id=$1 AND employee_id=$2`
)

func (b *lineBatch) add(runID int64, departmentID *int64, result Result) error {
	breakdown, err := json.Marshal(result)
	if err != nil {
		return err
	}
	b.batch.Queue(insertLine, runID, result.EmployeeID, departmentID, result.PTKPCode, result.TERCategory, result.BaseSalary, result.Allowances, result.Overtime, result.THR, result.Gross, result.EmployeeBPJS, result.EmployerBPJS, result.PPh21, result.OtherDeductions, result.NetPay, breakdown)
	for _, item := range result.Items {
		if item.Kind == KindDeduction {
			b.batch.Queue(insertDeduction, runID, result.EmployeeID, item.ComponentID, item.Code, item.Name, item.Amount)
		}
	}
	return nil
}

// PersonProblem says why somebody's pay cannot be calculated.
type PersonProblem struct {
	Name string
	Err  error
}

// PeopleError lists everybody whose pay cannot be calculated.
type PeopleError []PersonProblem

func (e PeopleError) Error() string {
	var id, en []string
	for _, p := range e {
		reason := [2]string{"angka tidak masuk akal", "a figure makes no sense"}
		var around *RunError
		var gap *MonthsError
		switch {
		case errors.As(p.Err, &around) && around.Later:
			reason = [2]string{"periode sesudahnya, " + around.Period + ", sudah diajukan tanpa penggajian ini", "the later period " + around.Period + " was submitted without this payroll"}
		case errors.As(p.Err, &around):
			reason = [2]string{"penggajian periode " + around.Period + " belum dibukukan", "the payroll of period " + around.Period + " is not posted yet"}
		case errors.Is(p.Err, ErrMonthsTwice):
			reason = [2]string{"angka awal pajaknya untuk lebih banyak bulan daripada yang tidak dibayar di sini", "the opening figures of the tax are for more months than were not paid here"}
		case errors.Is(p.Err, ErrNothingLeft):
			reason = [2]string{"potongannya melebihi upah setelah pajak", "the deductions exceed the pay after tax"}
		case errors.Is(p.Err, ErrMissingRule):
			reason = [2]string{"status PTKP atau tarif tidak dikenal", "unknown PTKP status or rate"}
		case errors.Is(p.Err, ErrNotPaid):
			reason = [2]string{"mempunyai tambahan, potongan atau THR tetapi tidak dibayar pada periode ini; hapus dahulu", "has a one-off or a holiday allowance but is not paid in this period; remove it first"}
		case errors.As(p.Err, &gap):
			reason = [2]string{fmt.Sprintf("angka pajak %d bulan tahun ini belum ada; isi angka awal di halaman pajak setahun", gap.Missing), fmt.Sprintf("tax figures of %d months of this year are missing; enter opening figures on the page of the annual tax", gap.Missing)}
		}
		id, en = append(id, p.Name+" ("+reason[0]+")"), append(en, p.Name+" ("+reason[1]+")")
	}
	return "Tidak dapat dihitung: " + strings.Join(id, "; ") + " / Cannot be calculated: " + strings.Join(en, "; ")
}
