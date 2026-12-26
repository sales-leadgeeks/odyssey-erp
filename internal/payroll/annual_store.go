package payroll

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// AnnualRule holds the rates for the tax of a year, from a year on. It counts once somebody else has
// reviewed it.
type AnnualRule struct {
	ID               int64
	FromYear         int
	JobExpenseBPS    int64
	JobExpenseCap    Money // a month
	Rounding         Money
	Source           string
	CreatedBy        int64
	Author, Reviewer string
	Used             bool
	Replaced         bool // by later ones of the same year
	Brackets         []PPh21AnnualBracket
}

// JobExpense is the rate of the job expense in per cent.
func (r AnnualRule) JobExpense() string { return percent(r.JobExpenseBPS) }

// Percent is the rate of a bracket.
func (b PPh21AnnualBracket) Percent() string { return percent(b.RateBPS) }

func percent(bps int64) string { return multiplier(bps * 100) }

func (r AnnualRule) policy() PPh21AnnualPolicy {
	return PPh21AnnualPolicy{JobExpenseRateBPS: r.JobExpenseBPS, TaxableRoundingUnit: r.Rounding, ProgressiveBrackets: r.Brackets}
}

type rowsQuerier interface {
	rowQuerier
	querier
}

// annualRules reads the rules of a company. The first of a year that somebody has reviewed counts.
func annualRules(ctx context.Context, q rowsQuerier, companyID int64) ([]AnnualRule, error) {
	rows, err := q.Query(ctx, `SELECT r.id,r.from_year,r.job_expense_rate_bps,r.job_expense_cap_month,r.rounding_unit,r.source,r.created_by,COALESCE(NULLIF(a.name,''),a.email),COALESCE(NULLIF(b.name,''),b.email,''),
			EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs p ON p.id=l.run_id AND p.company_id=r.company_id AND p.status<>'DRAFT' WHERE (l.breakdown->'Annual'->>'RuleID')::bigint=r.id)
		FROM payroll_annual_tax_rules r JOIN users a ON a.id=r.created_by LEFT JOIN users b ON b.id=r.reviewed_by WHERE r.company_id=$1 ORDER BY r.from_year DESC,r.reviewed_at DESC NULLS LAST,r.id DESC`, companyID)
	if err != nil {
		return nil, err
	}
	rules, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (r AnnualRule, err error) {
		err = row.Scan(&r.ID, &r.FromYear, &r.JobExpenseBPS, &r.JobExpenseCap, &r.Rounding, &r.Source, &r.CreatedBy, &r.Author, &r.Reviewer, &r.Used)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	holds := map[int]bool{}
	for i := range rules {
		rules[i].Replaced = rules[i].Reviewer != "" && holds[rules[i].FromYear]
		holds[rules[i].FromYear] = holds[rules[i].FromYear] || rules[i].Reviewer != ""
		if rows, err = q.Query(ctx, `SELECT upper_bound,rate_bps FROM payroll_annual_tax_brackets WHERE rule_id=$1 ORDER BY upper_bound NULLS LAST`, rules[i].ID); err != nil {
			return nil, err
		}
		if rules[i].Brackets, err = pgx.CollectRows(rows, pgx.RowToStructByPos[PPh21AnnualBracket]); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

// AnnualRules lists the rules of a company for the tax of a year.
func (r *Repository) AnnualRules(ctx context.Context, companyID int64) ([]AnnualRule, error) {
	return annualRules(ctx, r.pool, companyID)
}

// AddAnnualRule stores rates for the tax of a year. Somebody else has to review them.
func (r *Repository) AddAnnualRule(ctx context.Context, companyID, actorID int64, in AnnualRule) error {
	in.Source = strings.TrimSpace(in.Source)
	slices.SortStableFunc(in.Brackets, func(a, b PPh21AnnualBracket) int {
		switch {
		case a.UpperBound == nil && b.UpperBound == nil:
			return 0
		case a.UpperBound == nil:
			return 1
		case b.UpperBound == nil:
			return -1
		}
		return int(min(max(*a.UpperBound-*b.UpperBound, -1), 1))
	})
	switch {
	case in.FromYear < 2000 || in.FromYear > 2200:
		return invalid("Isi tahun pajak pertama", "Enter the first tax year")
	case in.JobExpenseBPS < 0 || in.JobExpenseBPS > 10000 || in.JobExpenseCap <= 0:
		return invalid("Isi persentase dan batas biaya jabatan sebulan", "Enter the rate of the job expense and its limit a month")
	case in.Rounding <= 0:
		return invalid("Isi pembulatan penghasilan kena pajak", "Enter the rounding of the taxable income")
	case in.Source == "" || len(in.Source) > 500:
		return invalid("Sebutkan sumber resminya", "Name the official source")
	case !validAnnualBrackets(in.Brackets):
		return invalid("Isi lapisan tarif dengan batas atas yang berbeda, dan satu lapisan terakhir tanpa batas", "Enter brackets with different upper limits, and one last bracket without a limit")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil { // runs that are calculated now
			return err
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO payroll_annual_tax_rules(company_id,from_year,job_expense_rate_bps,job_expense_cap_month,rounding_unit,source,created_by) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			companyID, in.FromYear, in.JobExpenseBPS, int64(in.JobExpenseCap), int64(in.Rounding), in.Source, actorID).Scan(&id)
		if err != nil {
			return err
		}
		for _, bracket := range in.Brackets {
			if _, err := tx.Exec(ctx, `INSERT INTO payroll_annual_tax_brackets(rule_id,upper_bound,rate_bps) VALUES($1,$2,$3)`, id, bracket.UpperBound, bracket.RateBPS); err != nil {
				return err
			}
		}
		return record(ctx, tx, companyID, actorID, "payroll.annual_rule.added", "payroll_annual_tax_rule", id, map[string]any{"from_year": in.FromYear, "source": in.Source})
	})
}

// ReviewAnnualRule lets a rule count. Whoever entered it cannot.
func (r *Repository) ReviewAnnualRule(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var author int64
		var reviewed bool
		if err := tx.QueryRow(ctx, `SELECT created_by,reviewed_at IS NOT NULL FROM payroll_annual_tax_rules WHERE id=$2 AND company_id=$1 FOR UPDATE`, companyID, id).Scan(&author, &reviewed); err != nil {
			return err
		}
		switch {
		case reviewed:
			return nil
		case author == actorID:
			return invalid("Orang lain harus meninjau aturan yang Anda masukkan", "Somebody else has to review the rules that you entered")
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_annual_tax_rules SET reviewed_by=$2,reviewed_at=NOW() WHERE id=$1`, id, actorID); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.annual_rule.reviewed", "payroll_annual_tax_rule", id, nil)
	})
}

// DeleteAnnualRule deletes a rule that nobody has approved. One that was approved is corrected with
// another: otherwise one person could bring back the rules before it.
func (r *Repository) DeleteAnnualRule(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM payroll_annual_tax_rules WHERE id=$2 AND company_id=$1 AND reviewed_at IS NULL`, companyID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Aturan ini sudah disetujui; perbaiki dengan memasukkan yang baru", "These rules were approved; correct them by entering new ones")
		}
		return record(ctx, tx, companyID, actorID, "payroll.annual_rule.deleted", "payroll_annual_tax_rule", id, nil)
	})
}

// pensionOfLine is what an employee paid for old age with a line l: the part that reduces the income of
// the year.
const pensionOfLine = `(SELECT COALESCE(SUM((c->>'Employee')::bigint),0) FROM jsonb_array_elements(CASE jsonb_typeof(l.breakdown->'Contributions') WHEN 'array' THEN l.breakdown->'Contributions' ELSE '[]' END) c WHERE c->>'Program' IN ('JHT','JP'))`

// unpaidMonths counts the months of the tax year before period $1 in which each of the employees $2 was
// employed and got no payroll. Both are of company $3. A month has the periods that were paid in it; where there is none, or
// none that was paid here, it is as long as period $1 and as far from its pay day, unless a period that
// was paid in another month has all of its days.
const unpaidMonths = `WITH now AS (SELECT * FROM payroll_periods WHERE id=$1 AND company_id=$3),
	months AS (SELECT m AS month,(EXTRACT(MONTH FROM now.pay_date)-EXTRACT(MONTH FROM m))::int AS ago FROM now,GENERATE_SERIES(DATE_TRUNC('year',now.pay_date::timestamp),DATE_TRUNC('month',now.pay_date::timestamp)-INTERVAL '1 month',INTERVAL '1 month') m),
	here AS (SELECT m.month,o.starts_on AS first,LEAST(o.pay_date,o.ends_on) AS last FROM now JOIN months m ON TRUE JOIN payroll_periods o ON o.company_id=now.company_id AND DATE_TRUNC('month',o.pay_date::timestamp)=m.month AND (o.status='OPEN' OR EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=o.id AND r.status='POSTED'))),
	windows AS (SELECT * FROM here UNION ALL SELECT m.month,w.first,w.last FROM now CROSS JOIN months m CROSS JOIN LATERAL (SELECT (now.starts_on-MAKE_INTERVAL(months=>m.ago))::date AS first,(LEAST(now.pay_date,now.ends_on)-MAKE_INTERVAL(months=>m.ago))::date AS last) w
		WHERE NOT EXISTS (SELECT 1 FROM here h WHERE h.month=m.month) AND NOT EXISTS (SELECT 1 FROM payroll_periods o WHERE o.company_id=now.company_id AND o.starts_on<=w.first AND o.ends_on>=w.last AND (o.status='OPEN' OR EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=o.id AND r.status='POSTED'))))
	SELECT e.id,COUNT(DISTINCT w.month)::int FROM windows w JOIN hr_employees e ON e.id=ANY($2) AND e.company_id=$3
	WHERE e.hire_date<=w.last AND (e.termination_date IS NULL OR e.termination_date>=w.first)
		AND (NOT EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.valid_from<=w.last AND (j.valid_to IS NULL OR j.valid_to>=w.first))
			OR EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.status='ACTIVE' AND j.valid_from<=w.last AND (j.valid_to IS NULL OR j.valid_to>=w.first)))
		AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' JOIN payroll_periods o ON o.id=r.period_id WHERE l.employee_id=e.id AND DATE_TRUNC('month',o.pay_date::timestamp)=w.month)
	GROUP BY e.id`

// monthsWithoutPayroll counts the calendar months of the tax year before that of the pay day of period
// $1 in which each of the employees $2 was employed and got no payroll. It is the most that opening
// figures can be for; unpaidMonths, the least, leaves out a month in which nobody could be paid for them.
const monthsWithoutPayroll = `SELECT e.id,COUNT(*)::int FROM payroll_periods now JOIN hr_employees e ON e.id=ANY($2) AND e.company_id=$3
	JOIN LATERAL GENERATE_SERIES(DATE_TRUNC('year',now.pay_date::timestamp),DATE_TRUNC('month',now.pay_date::timestamp)-INTERVAL '1 month',INTERVAL '1 month') m ON e.hire_date<m+INTERVAL '1 month' AND (e.termination_date IS NULL OR e.termination_date>=m)
	WHERE now.id=$1 AND now.company_id=$3 AND (NOT EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.valid_from<m+INTERVAL '1 month' AND (j.valid_to IS NULL OR j.valid_to>=m))
			OR EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.status='ACTIVE' AND j.valid_from<m+INTERVAL '1 month' AND (j.valid_to IS NULL OR j.valid_to>=m)))
		AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' JOIN payroll_periods o ON o.id=r.period_id WHERE l.employee_id=e.id AND DATE_TRUNC('month',o.pay_date::timestamp)=m)
	GROUP BY e.id`

// loadAnnual returns what the tax year of employees had before a run that is their last tax period.
// works says whether the run pays them, and not only settles what was withheld.
func loadAnnual(ctx context.Context, tx pgx.Tx, run Run, ids []int64, works bool) (map[int64]*AnnualBasis, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	year, month := run.PayDate.Year(), int(run.PayDate.Month())
	rules, err := annualRules(ctx, tx, run.CompanyID)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(rules, func(r AnnualRule) bool { return r.Reviewer != "" && r.FromYear <= year })
	if i < 0 {
		return nil, ErrNoAnnualRules
	}
	basis := map[int64]*AnnualBasis{}
	for _, id := range ids {
		basis[id] = &AnnualBasis{RuleID: rules[i].ID, Policy: rules[i].policy(), CapMonth: rules[i].JobExpenseCap, Month: month}
		if works {
			basis[id].Months = 1
		}
	}
	rows, err := tx.Query(ctx, `SELECT l.employee_id,EXTRACT(MONTH FROM p.pay_date)::int,SUM(COALESCE((l.breakdown->>'TaxableGross')::bigint,l.gross::bigint))::bigint,SUM(l.pph21)::bigint,SUM(`+pensionOfLine+`)::bigint
		FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=$2
		WHERE l.employee_id=ANY($3) AND r.id<>$4 GROUP BY 1,2`, run.CompanyID, year, ids, run.ID)
	if err != nil {
		return nil, err
	}
	var employee int64
	var paid PPh21Period
	var pension Money
	if _, err = pgx.ForEachRow(rows, []any{&employee, &paid.Month, &paid.Gross, &paid.Withheld, &pension}, func() error {
		b := basis[employee]
		b.Earlier, b.Pension = append(b.Earlier, paid), b.Pension+pension
		if paid.Month != month || !works {
			b.Months++
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Months of this year in which they were employed and were not paid here: opening figures say what
	// they had then, also if it was nothing.
	missing := map[int64]int{}
	if rows, err = tx.Query(ctx, unpaidMonths, run.PeriodID, ids, run.CompanyID); err != nil {
		return nil, err
	}
	var months int
	if _, err = pgx.ForEachRow(rows, []any{&employee, &months}, func() error {
		missing[employee], basis[employee].Problem = months, &MonthsError{Missing: months}
		return nil
	}); err != nil {
		return nil, err
	}
	most := map[int64]int{}
	if rows, err = tx.Query(ctx, monthsWithoutPayroll, run.PeriodID, ids, run.CompanyID); err != nil {
		return nil, err
	}
	if _, err = pgx.ForEachRow(rows, []any{&employee, &months}, func() error {
		most[employee] = months
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, `SELECT employee_id,months,gross,withheld,pension FROM payroll_tax_openings WHERE tax_year=$1 AND employee_id=ANY($2)`, year, ids); err != nil {
		return nil, err
	}
	if _, err = pgx.ForEachRow(rows, []any{&employee, &months, &paid.Gross, &paid.Withheld, &pension}, func() error {
		b := basis[employee]
		paid.Month = 0
		b.Earlier, b.Pension, b.Months = append(b.Earlier, paid), b.Pension+pension, b.Months+months
		switch {
		case months < missing[employee]:
			b.Problem = &MonthsError{Missing: missing[employee] - months}
		case months > max(missing[employee], most[employee]):
			b.Problem = ErrMonthsTwice
		default:
			b.Problem = nil
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, `SELECT l.employee_id,SUM((i->>'Amount')::bigint)::bigint FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=$2
		CROSS JOIN LATERAL jsonb_array_elements(CASE jsonb_typeof(l.breakdown->'Items') WHEN 'array' THEN l.breakdown->'Items' ELSE '[]' END) i
		WHERE i->>'Religious'='true' AND l.employee_id=ANY($3) AND r.id<>$4 GROUP BY 1`, run.CompanyID, year, ids, run.ID); err != nil {
		return nil, err
	}
	var given Money
	if _, err = pgx.ForEachRow(rows, []any{&employee, &given}, func() error {
		basis[employee].Religious = given
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, `SELECT employee_id,net,withheld FROM payroll_former_employers WHERE tax_year=$1 AND employee_id=ANY($2)`, year, ids); err != nil {
		return nil, err
	}
	var former FormerIncome
	if _, err = pgx.ForEachRow(rows, []any{&employee, &former.Net, &former.Withheld}, func() error {
		basis[employee].Former = former
		return nil
	}); err != nil {
		return nil, err
	}
	// What was given back by hand to somebody who has come back since.
	if rows, err = tx.Query(ctx, `SELECT employee_id,returned FROM payroll_tax_settled WHERE tax_year=$1 AND employee_id=ANY($2)`, year, ids); err != nil {
		return nil, err
	}
	var returned Money
	_, err = pgx.ForEachRow(rows, []any{&employee, &returned}, func() error {
		basis[employee].Earlier = append(basis[employee].Earlier, PPh21Period{Withheld: -returned})
		return nil
	})
	return basis, err
}

// otherRun is a payroll of the same tax year that stands in the way of one.
type otherRun struct {
	RunError
	SameMonth bool
	Annual    bool // it has settled the year
}

// matters says whether a payroll has to wait for the other one. The last tax period needs all of the
// year, any other one its month, and nothing can come before what has settled the year.
func (o otherRun) matters(last bool) bool { return last || o.SameMonth || o.Later && o.Annual }

// otherRuns finds payrolls of the tax year of a run that would be left out of it: earlier ones that are
// not posted, and later ones that were submitted. The first of an employee is the earliest.
func otherRuns(ctx context.Context, tx pgx.Tx, run Run, ids []int64) (map[int64][]otherRun, error) {
	rows, err := tx.Query(ctx, `SELECT e.id,p.code,p.later,DATE_TRUNC('month',p.pay_date::timestamp)=DATE_TRUNC('month',now.pay_date::timestamp),COALESCE(line.annual,FALSE)
		FROM payroll_periods now JOIN LATERAL (SELECT o.*,(o.pay_date,o.starts_on)>(now.pay_date,now.starts_on) AS later FROM payroll_periods o WHERE o.company_id=now.company_id AND o.id<>now.id AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM now.pay_date)) p ON TRUE JOIN hr_employees e ON e.id=ANY($2)
		LEFT JOIN LATERAL (SELECT BOOL_OR(l.breakdown->'Annual'->>'RuleID' IS NOT NULL) AS annual FROM payroll_runs r JOIN payroll_run_lines l ON l.run_id=r.id AND l.employee_id=e.id WHERE p.later AND r.period_id=p.id AND r.status IN ('APPROVAL','POSTED') HAVING COUNT(*)>0) line ON TRUE
		WHERE now.id=$1 AND CASE WHEN p.later THEN line.annual IS NOT NULL
			ELSE p.status='OPEN' AND NOT EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id AND r.status='POSTED') AND `+payrollEligibleEmployeeSQL+` AND EXISTS `+salaryOfPeriod+` END
		ORDER BY p.pay_date,p.starts_on`, run.PeriodID, ids)
	if err != nil {
		return nil, err
	}
	others := map[int64][]otherRun{}
	var employee int64
	var other otherRun
	_, err = pgx.ForEachRow(rows, []any{&employee, &other.Period, &other.Later, &other.SameMonth, &other.Annual}, func() error {
		others[employee] = append(others[employee], other)
		return nil
	})
	return others, err
}

// inTheWay returns what an employee's pay has to wait for, or nil.
func inTheWay(others []otherRun, last bool) error {
	for _, other := range others {
		if other.matters(last) {
			found := other.RunError
			return &found
		}
	}
	return nil
}

// monthSoFar returns what other payrolls of the month of a run had, by employee.
func monthSoFar(ctx context.Context, tx pgx.Tx, run Run) (map[int64]MonthSoFar, error) {
	rows, err := tx.Query(ctx, `SELECT l.employee_id,SUM(COALESCE((l.breakdown->>'TaxableGross')::bigint,l.gross::bigint))::bigint,SUM(l.pph21)::bigint
		FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' AND r.id<>$2 JOIN payroll_periods p ON p.id=r.period_id AND DATE_TRUNC('month',p.pay_date::timestamp)=DATE_TRUNC('month',$3::timestamp) GROUP BY 1`, run.CompanyID, run.ID, run.PayDate)
	if err != nil {
		return nil, err
	}
	months := map[int64]MonthSoFar{}
	var employee int64
	var month MonthSoFar
	_, err = pgx.ForEachRow(rows, []any{&employee, &month.Gross, &month.Withheld}, func() error {
		months[employee] = month
		return nil
	})
	return months, err
}

// notSettled finds employees e of the company of period p who had income in the year in which it is
// paid, and whose tax of that year nobody has settled: everybody who left before it, and in the last
// payroll of the year everybody else, who may be on leave or without a salary. last is their latest
// line, also of a run that waits for approval.
const notSettled = `hr_employees e ON e.company_id=p.company_id
	JOIN LATERAL (SELECT l.department_id,l.ptkp_code,o.pay_date,l.breakdown->'Annual'->>'RuleID' AS rule FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status IN ('APPROVAL','POSTED') JOIN payroll_periods o ON o.id=r.period_id AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM p.pay_date) AND (o.pay_date,o.starts_on)<(p.pay_date,p.starts_on)
		WHERE l.employee_id=e.id ORDER BY o.pay_date DESC,o.starts_on DESC LIMIT 1) last ON last.rule IS NULL AND NOT EXISTS (SELECT 1 FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=EXTRACT(YEAR FROM p.pay_date) AND d.until>=last.pay_date)
		AND (e.termination_date<p.starts_on OR EXTRACT(MONTH FROM p.pay_date)=12 AND NOT EXISTS (SELECT 1 FROM payroll_periods o WHERE o.company_id=p.company_id AND o.status='OPEN' AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM p.pay_date) AND (o.pay_date,o.starts_on)>(p.pay_date,p.starts_on)))`

// yearsLeftOpen counts who was paid by a company in the year before a day, and whose tax of that year
// nobody has settled.
const yearsLeftOpen = `SELECT COUNT(*) FROM (SELECT DISTINCT ON (l.employee_id) l.employee_id,p.pay_date,l.breakdown->'Annual'->>'RuleID' AS rule FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=EXTRACT(YEAR FROM $2::date)-1 ORDER BY l.employee_id,p.pay_date DESC,p.starts_on DESC) last
	WHERE last.rule IS NULL AND NOT EXISTS (SELECT 1 FROM payroll_tax_settled d WHERE d.employee_id=last.employee_id AND d.tax_year=EXTRACT(YEAR FROM $2::date)-1 AND d.until>=last.pay_date)`

// settleOthers adds a line for those whose year nobody else settles, if they get tax back. A line
// cannot ask for money; they pay what is missing with their own return, and the page of the run
// names them. paid are those whom the run pays.
func settleOthers(ctx context.Context, tx pgx.Tx, run Run, paid map[int64]bool, rules Rules, policy Policy, lines *lineBatch) error {
	rows, err := tx.Query(ctx, `SELECT e.id,last.department_id,last.ptkp_code FROM payroll_periods p JOIN `+notSettled+`
		WHERE p.id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_adjustments a WHERE a.period_id=p.id AND a.employee_id=e.id) AND NOT EXISTS (SELECT 1 FROM payroll_thr t WHERE t.period_id=p.id AND t.employee_id=e.id) ORDER BY e.id`, run.PeriodID)
	if err != nil {
		return err
	}
	type person struct {
		ID           int64
		DepartmentID *int64
		PTKP         string
	}
	people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[person])
	if err != nil {
		return err
	}
	people = slices.DeleteFunc(people, func(p person) bool { return paid[p.ID] })
	var ids []int64
	for _, p := range people {
		ids = append(ids, p.ID)
	}
	basis, err := loadAnnual(ctx, tx, run, ids, false)
	if errors.Is(err, ErrNoAnnualRules) {
		return nil // the others can be paid without them
	}
	if err != nil {
		return err
	}
	others, err := otherRuns(ctx, tx, run, ids)
	if err != nil {
		return err
	}
	policy.RoundingUnit = 1 // tax that comes back is no wage
	for _, p := range people {
		if inTheWay(others[p.ID], true) != nil {
			continue
		}
		result, err := Calculate(Input{EmployeeID: p.ID, PTKPCode: p.PTKP, LeaveDaysExact: "0", Annual: basis[p.ID]}, rules, policy)
		if err != nil || result.Short > 0 {
			continue
		}
		if err := lines.add(run.ID, p.DepartmentID, result); err != nil {
			return err
		}
	}
	return nil
}

// Opening is what somebody had in a tax year before Odyssey paid them.
type Opening struct {
	EmployeeID               int64
	Year, Months             int
	Gross, Pension, Withheld Money
	Source                   string
}

// settledYear says whether the latest payroll of an employee in a year has settled its tax for good. As
// long as there is a later period for them, that one settles it once more.
const settledYear = `SELECT COALESCE((SELECT l.breakdown->'Annual'->>'RuleID' IS NOT NULL AND NOT EXISTS (SELECT 1 FROM payroll_periods p WHERE p.company_id=e.company_id AND p.status='OPEN' AND EXTRACT(YEAR FROM p.pay_date)=$2 AND (p.pay_date,p.starts_on)>(o.pay_date,o.starts_on) AND ` + payrollEligibleEmployeeSQL + `)
	FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id JOIN payroll_runs r ON r.id=l.run_id AND r.status IN ('APPROVAL','POSTED') JOIN payroll_periods o ON o.id=r.period_id
	WHERE l.employee_id=$1 AND EXTRACT(YEAR FROM o.pay_date)=$2 ORDER BY o.pay_date DESC,o.starts_on DESC LIMIT 1),FALSE)`

// SetOpening stores the opening figures of somebody, found by number.
func (r *Repository) SetOpening(ctx context.Context, companyID, actorID int64, employee string, in Opening) error {
	in.Source = strings.TrimSpace(in.Source)
	if err := in.valid(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil { // runs that are calculated now
			return err
		}
		_, err := setOpening(ctx, tx, companyID, actorID, employee, in)
		return err
	})
}

func (in Opening) valid() error {
	switch {
	case in.Year < 2000 || in.Year > 2200:
		return invalid("Isi tahun pajak", "Enter the tax year")
	case in.Months < 0 || in.Months > 12:
		return invalid("Jumlah bulan antara 0 dan 12", "The number of months is between 0 and 12")
	case in.Gross < 0 || in.Pension < 0 || in.Withheld < 0 || in.Pension+in.Withheld > in.Gross:
		return invalid("Iuran dan pajak tidak dapat melebihi penghasilan bruto", "Contributions and tax cannot exceed the gross income")
	case in.Source == "" || len(in.Source) > 200:
		return invalid("Sebutkan asal angkanya", "Say where the figures come from")
	}
	return nil
}

func setOpening(ctx context.Context, tx pgx.Tx, companyID, actorID int64, employee string, in Opening) (id int64, err error) {
	if id, err = employeeByNumber(ctx, tx, companyID, employee); err != nil {
		return 0, err
	}
	if err := unsettled(ctx, tx, id, in.Year); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO payroll_tax_openings(employee_id,tax_year,months,gross,pension,withheld,source,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT(employee_id,tax_year) DO UPDATE SET months=EXCLUDED.months,gross=EXCLUDED.gross,pension=EXCLUDED.pension,withheld=EXCLUDED.withheld,source=EXCLUDED.source,created_by=EXCLUDED.created_by,created_at=NOW()`,
		id, in.Year, in.Months, int64(in.Gross), int64(in.Pension), int64(in.Withheld), in.Source, actorID); err != nil {
		return 0, err
	}
	return id, record(ctx, tx, companyID, actorID, "payroll.tax_opening.set", "hr_employee", id, map[string]any{"year": in.Year, "months": in.Months, "source": in.Source})
}

// ImportOpenings stores the opening figures of many employees, copied from a spreadsheet: a line for each with the
// number, the months, gross, pension and tax. It takes all lines or none, and says what is wrong with which.
func (r *Repository) ImportOpenings(ctx context.Context, companyID, actorID int64, year int, source, text string) (count int, err error) {
	source = strings.TrimSpace(source)
	var wrong, inEnglish []string
	bad := func(line int, indonesian, english string) {
		if len(wrong) < 20 {
			wrong, inEnglish = append(wrong, fmt.Sprintf("baris %d: %s", line, indonesian)), append(inEnglish, fmt.Sprintf("line %d: %s", line, english))
		}
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		lines := map[int64]int{}
		for at, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if at >= 2000 {
				return invalid("Paling banyak 2.000 baris sekaligus", "At most 2,000 lines at once")
			}
			employee, in, err := openingLine(line)
			if err == nil {
				in.Year, in.Source = year, source
				err = in.valid()
			}
			var id int64
			if err == nil {
				id, err = setOpening(ctx, tx, companyID, actorID, employee, in)
			}
			var known *shared.ValidationError
			switch {
			case err == nil && lines[id] != 0:
				bad(at+1, "karyawan ini sudah ada di baris "+strconv.Itoa(lines[id]), "this employee is on line "+strconv.Itoa(lines[id])+" already")
			case err == nil:
				lines[id] = at + 1
				count++
			case errors.As(err, &known):
				indonesian, english, _ := strings.Cut(known.Message, " / ")
				bad(at+1, indonesian, english)
			default:
				return err
			}
		}
		if len(wrong) > 0 {
			return invalid("Tidak ada yang disimpan. "+strings.Join(wrong, "; "), "Nothing was stored. "+strings.Join(inEnglish, "; "))
		}
		if count == 0 {
			return invalid("Tempelkan paling sedikit satu baris", "Paste at least one line")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// grouped is a number whose thousands are told apart, as 72.000.000 or 72,000,000.
var grouped = regexp.MustCompile(`^\d{1,3}(\.\d{3})+$|^\d{1,3}(,\d{3})+$`)

// openingLine reads a line of a spreadsheet: cells between tabs, or else semicolons or commas.
func openingLine(line string) (employee string, in Opening, err error) {
	cells := strings.Split(strings.TrimRight(line, "\r"), "\t")
	for _, sign := range []string{";", ","} {
		if len(cells) == 1 {
			cells = strings.Split(line, sign)
		}
	}
	for i := range cells {
		cells[i] = strings.Trim(strings.TrimSpace(cells[i]), `"`)
	}
	for len(cells) > 5 && cells[len(cells)-1] == "" {
		cells = cells[:len(cells)-1]
	}
	if len(cells) != 5 || cells[0] == "" {
		return "", in, invalid("Isi lima kolom: nomor karyawan, jumlah bulan, bruto, iuran JHT dan JP, PPh 21", "Fill in five columns: employee number, months, gross, JHT and JP, PPh 21")
	}
	if in.Months, err = strconv.Atoi(cells[1]); err != nil {
		return "", in, invalid("Jumlah bulan antara 0 dan 12", "The number of months is between 0 and 12")
	}
	for i, amount := range []*Money{&in.Gross, &in.Pension, &in.Withheld} {
		cell := cells[i+2]
		if grouped.MatchString(cell) { // whole rupiah have no decimals
			cell = strings.NewReplacer(".", "", ",", "").Replace(cell)
		}
		if *amount, err = rupiah(cell); err != nil {
			return "", in, invalid("Kolom "+strconv.Itoa(i+3)+" bukan jumlah dalam rupiah bulat", "Column "+strconv.Itoa(i+3)+" is not an amount in whole rupiah")
		}
	}
	return cells[0], in, nil
}

// SetFormer stores what the certificate of a former employer says of a tax year; without any figure it is taken away.
func (r *Repository) SetFormer(ctx context.Context, companyID, actorID int64, employee string, year int, in FormerIncome, source string) error {
	source = strings.TrimSpace(source)
	switch {
	case year < 2000 || year > 2200:
		return invalid("Isi tahun pajak", "Enter the tax year")
	case in.Net < 0 || in.Withheld < 0 || in.Withheld > in.Net:
		return invalid("Pajaknya tidak dapat melebihi penghasilan neto", "The tax cannot exceed the net income")
	case source == "" || len(source) > 200:
		return invalid("Sebutkan nomor bukti potong dan pemberi kerjanya", "Name the certificate and the employer")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		id, err := employeeByNumber(ctx, tx, companyID, employee)
		if err != nil {
			return err
		}
		if err := unsettled(ctx, tx, id, year); err != nil {
			return err
		}
		if in == (FormerIncome{}) {
			_, err = tx.Exec(ctx, `DELETE FROM payroll_former_employers WHERE employee_id=$1 AND tax_year=$2`, id, year)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO payroll_former_employers(employee_id,tax_year,net,withheld,source,created_by) VALUES($1,$2,$3,$4,$5,$6)
				ON CONFLICT(employee_id,tax_year) DO UPDATE SET net=EXCLUDED.net,withheld=EXCLUDED.withheld,source=EXCLUDED.source,created_by=EXCLUDED.created_by,created_at=NOW()`, id, year, int64(in.Net), int64(in.Withheld), source, actorID)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.former_employer.set", "hr_employee", id, map[string]any{"year": year, "source": source})
	})
}

func unsettled(ctx context.Context, tx pgx.Tx, employeeID int64, year int) error {
	var settled bool
	if err := tx.QueryRow(ctx, settledYear, employeeID, year).Scan(&settled); err != nil {
		return err
	}
	if settled {
		return invalid("Pajak tahun itu sudah dihitung dalam penggajian yang diajukan", "The tax of that year was settled in a payroll that was submitted")
	}
	return nil
}

// RemoveOpening deletes the opening figures of an employee for a year.
func (r *Repository) RemoveOpening(ctx context.Context, companyID, actorID, employeeID int64, year int) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		if err := unsettled(ctx, tx, employeeID, year); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll_tax_openings o USING hr_employees e WHERE e.id=o.employee_id AND e.company_id=$1 AND o.employee_id=$2 AND o.tax_year=$3`, companyID, employeeID, year); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.tax_opening.removed", "hr_employee", employeeID, map[string]any{"year": year})
	})
}

// SettleElsewhere says that the tax of somebody's year was settled without Odyssey, and what they were
// given back in it. It is for people who left, and for years that are over. Without a reason the year is
// not settled after all, or no longer, and only what was given back counts.
func (r *Repository) SettleElsewhere(ctx context.Context, companyID, actorID, employeeID int64, year int, returned Money, reason string) error {
	reason = strings.TrimSpace(reason)
	switch {
	case len(reason) > 200:
		return invalid("Alasannya terlalu panjang", "The reason is too long")
	case returned < 0:
		return invalid("Jumlah tidak boleh negatif", "The amount cannot be negative")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		if err := unsettled(ctx, tx, employeeID, year); err != nil {
			return err
		}
		if reason == "" {
			tag, err := tx.Exec(ctx, `UPDATE payroll_tax_settled d SET until=NULL,returned=$4,created_by=$5,created_at=NOW() FROM hr_employees e WHERE e.id=d.employee_id AND e.company_id=$1 AND d.employee_id=$2 AND d.tax_year=$3`, companyID, employeeID, year, int64(returned), actorID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return invalid("Sebutkan bagaimana pajaknya diselesaikan", "Say how the tax was settled")
			}
			if _, err := tx.Exec(ctx, `DELETE FROM payroll_tax_settled d USING hr_employees e WHERE e.id=d.employee_id AND e.company_id=$1 AND d.employee_id=$2 AND d.tax_year=$3 AND d.returned=0`, companyID, employeeID, year); err != nil {
				return err
			}
			return record(ctx, tx, companyID, actorID, "payroll.tax_year.reopened", "hr_employee", employeeID, map[string]any{"year": year, "returned": int64(returned)})
		}
		tag, err := tx.Exec(ctx, `INSERT INTO payroll_tax_settled(employee_id,tax_year,reason,returned,created_by,until) SELECT e.id,$3::int,$4,$6,$5,COALESCE((SELECT MAX(p.pay_date) FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status IN ('APPROVAL','POSTED') JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=$3 WHERE l.employee_id=e.id),$7::date) FROM hr_employees e WHERE e.id=$2 AND e.company_id=$1 AND (EXTRACT(YEAR FROM e.termination_date)<=$3::int OR $3::int<EXTRACT(YEAR FROM $7::date))
			ON CONFLICT(employee_id,tax_year) DO UPDATE SET reason=EXCLUDED.reason,returned=EXCLUDED.returned,until=EXCLUDED.until,created_by=EXCLUDED.created_by,created_at=NOW()`, companyID, employeeID, year, reason, actorID, int64(returned), shared.BusinessToday())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Hanya untuk karyawan yang sudah berhenti, atau tahun yang sudah lewat", "Only for somebody who has left, or a year that is over")
		}
		return record(ctx, tx, companyID, actorID, "payroll.tax_year.settled_elsewhere", "hr_employee", employeeID, map[string]any{"year": year, "reason": reason, "returned": int64(returned)})
	})
}

// TaxYear is the tax of somebody's year so far.
type TaxYear struct {
	EmployeeID                                 int64
	Number, Name, TaxID, PTKP                  string
	Months                                     int64
	Gross, Pension, Withheld                   Money
	Opened                                     bool   // with opening figures
	Source                                     string // of the opening figures
	Final                                      bool   // the year was settled, with these figures
	Left                                       bool   // and nobody has settled it, if it is not Final
	Elsewhere                                  string // why it needs no settling here
	Returned                                   Money  // what was given back in the year without Odyssey
	JobExpense, Net, PTKPAnnual, Taxable, Owed Money
	Religious                                  Money // of a year that was settled
	Former                                     FormerIncome
	FormerSource                               string
}

// Short is what was withheld too little of a year that is settled.
func (y TaxYear) Short() Money {
	if !y.Final {
		return 0
	}
	return max(y.Owed-y.Withheld, 0)
}

// TaxYears lists the tax of a year by employee.
func (r *Repository) TaxYears(ctx context.Context, companyID int64, year int) ([]TaxYear, error) {
	rows, err := r.pool.Query(ctx, `WITH paid AS (
			SELECT l.employee_id,EXTRACT(MONTH FROM p.pay_date)::int AS month,COALESCE((l.breakdown->>'TaxableGross')::bigint,l.gross::bigint) AS gross,l.pph21::bigint AS tax,`+pensionOfLine+` AS pension,l.ptkp_code,l.breakdown->'Annual' AS annual,p.pay_date,p.starts_on
			FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=$2),
		sums AS (SELECT employee_id,COUNT(DISTINCT month) AS months,SUM(gross) AS gross,SUM(tax) AS tax,SUM(pension) AS pension FROM paid GROUP BY 1),
		latest AS (SELECT DISTINCT ON (employee_id) employee_id,ptkp_code,annual,pay_date FROM paid ORDER BY employee_id,pay_date DESC,starts_on DESC)
		SELECT e.id,e.employee_number,e.name,e.tax_id,COALESCE(latest.ptkp_code,''),LEAST(COALESCE(s.months,0)+COALESCE(o.months,0),12)::bigint,(COALESCE(s.gross,0)+COALESCE(o.gross,0))::bigint,(COALESCE(s.pension,0)+COALESCE(o.pension,0))::bigint,(COALESCE(s.tax,0)+COALESCE(o.withheld,0)+COALESCE(f.withheld,0)-COALESCE((SELECT d.returned FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=$2),0))::bigint,
			o.employee_id IS NOT NULL,COALESCE(o.source,''),COALESCE((latest.annual->>'RuleID')::bigint,0)>0 AND (latest.annual->>'GrossIncome')::bigint=COALESCE(s.gross,0)+COALESCE(o.gross,0),COALESCE(EXTRACT(YEAR FROM e.termination_date)<=$2,FALSE),COALESCE((SELECT d.reason FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=$2 AND (d.until>=latest.pay_date OR latest.pay_date IS NULL AND d.until IS NOT NULL)),''),COALESCE((SELECT d.returned FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=$2),0),
			COALESCE((latest.annual->>'JobExpense')::bigint,0),COALESCE((latest.annual->>'NetIncome')::bigint,0),COALESCE((latest.annual->>'PTKPAnnual')::bigint,0),COALESCE((latest.annual->>'TaxableIncome')::bigint,0),COALESCE((latest.annual->>'AnnualPPh21')::bigint,0),COALESCE((latest.annual->>'MandatoryReligiousContribution')::bigint,0),COALESCE(f.net,0),COALESCE(f.withheld,0),COALESCE(f.source,'')
		FROM hr_employees e LEFT JOIN sums s ON s.employee_id=e.id LEFT JOIN latest ON latest.employee_id=e.id LEFT JOIN payroll_tax_openings o ON o.employee_id=e.id AND o.tax_year=$2 LEFT JOIN payroll_former_employers f ON f.employee_id=e.id AND f.tax_year=$2
		WHERE e.company_id=$1 AND (s.employee_id IS NOT NULL OR o.employee_id IS NOT NULL OR f.employee_id IS NOT NULL) ORDER BY e.name,e.id`, companyID, year)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (y TaxYear, err error) {
		err = row.Scan(&y.EmployeeID, &y.Number, &y.Name, &y.TaxID, &y.PTKP, &y.Months, &y.Gross, &y.Pension, &y.Withheld, &y.Opened, &y.Source, &y.Final, &y.Left, &y.Elsewhere, &y.Returned, &y.JobExpense, &y.Net, &y.PTKPAnnual, &y.Taxable, &y.Owed, &y.Religious, &y.Former.Net, &y.Former.Withheld, &y.FormerSource)
		return y, err
	})
}

// lastTaxPeriod says whether a run on a pay day is the last tax period of employee d.
func lastTaxPeriod(d draftRow, payDate time.Time) bool {
	return d.Leaves || payDate.Month() == time.December
}
