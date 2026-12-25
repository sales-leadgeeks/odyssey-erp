package payroll

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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

// DeleteAnnualRule deletes a rule that no submitted payroll was calculated with.
func (r *Repository) DeleteAnnualRule(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM payroll_annual_tax_rules r WHERE r.id=$2 AND r.company_id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs p ON p.id=l.run_id AND p.company_id=$1 AND p.status<>'DRAFT' WHERE (l.breakdown->'Annual'->>'RuleID')::bigint=r.id)`, companyID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Aturan ini sudah dipakai oleh penggajian", "A payroll was calculated with these rules")
		}
		return record(ctx, tx, companyID, actorID, "payroll.annual_rule.deleted", "payroll_annual_tax_rule", id, nil)
	})
}

// pensionOfLine is what an employee paid for old age with a line l: the part that reduces the income of
// the year.
const pensionOfLine = `(SELECT COALESCE(SUM((c->>'Employee')::bigint),0) FROM jsonb_array_elements(CASE jsonb_typeof(l.breakdown->'Contributions') WHEN 'array' THEN l.breakdown->'Contributions' ELSE '[]' END) c WHERE c->>'Program' IN ('JHT','JP'))`

// unpaidMonths counts the months of the tax year before period $1 in which each of the employees $2 was
// employed and got no payroll. A month has the periods that were paid in it; where there is none, or
// none that was paid here, it is as long as period $1 and as far from its pay day.
const unpaidMonths = `WITH now AS (SELECT * FROM payroll_periods WHERE id=$1),
	months AS (SELECT m AS month,(EXTRACT(MONTH FROM now.pay_date)-EXTRACT(MONTH FROM m))::int AS ago FROM now,GENERATE_SERIES(DATE_TRUNC('year',now.pay_date::timestamp),DATE_TRUNC('month',now.pay_date::timestamp)-INTERVAL '1 month',INTERVAL '1 month') m),
	here AS (SELECT m.month,o.starts_on AS first,LEAST(o.pay_date,o.ends_on) AS last FROM now JOIN months m ON TRUE JOIN payroll_periods o ON o.company_id=now.company_id AND DATE_TRUNC('month',o.pay_date::timestamp)=m.month AND (o.status='OPEN' OR EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=o.id AND r.status='POSTED'))),
	windows AS (SELECT * FROM here UNION ALL SELECT m.month,(now.starts_on-MAKE_INTERVAL(months=>m.ago))::date,(LEAST(now.pay_date,now.ends_on)-MAKE_INTERVAL(months=>m.ago))::date FROM now,months m WHERE NOT EXISTS (SELECT 1 FROM here h WHERE h.month=m.month))
	SELECT e.id,COUNT(DISTINCT w.month)::int FROM windows w JOIN hr_employees e ON e.id=ANY($2)
	WHERE e.hire_date<=w.last AND (e.termination_date IS NULL OR e.termination_date>=w.first)
		AND (NOT EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.valid_from<=w.last AND (j.valid_to IS NULL OR j.valid_to>=w.first))
			OR EXISTS (SELECT 1 FROM hr_employee_job_history j WHERE j.employee_id=e.id AND j.status='ACTIVE' AND j.valid_from<=w.last AND (j.valid_to IS NULL OR j.valid_to>=w.first)))
		AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' JOIN payroll_periods o ON o.id=r.period_id WHERE l.employee_id=e.id AND DATE_TRUNC('month',o.pay_date::timestamp)=w.month)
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
	if rows, err = tx.Query(ctx, unpaidMonths, run.PeriodID, ids); err != nil {
		return nil, err
	}
	var months int
	if _, err = pgx.ForEachRow(rows, []any{&employee, &months}, func() error {
		missing[employee], basis[employee].Problem = months, &MonthsError{Missing: months}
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
		case months > missing[employee]+1: // one month can have been paid in part
			b.Problem = ErrMonthsTwice
		default:
			b.Problem = nil
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// A payroll of the year that is not posted would be left out, and one that comes later has
	// counted without this one.
	if rows, err = tx.Query(ctx, `SELECT e.id,p.code,p.later FROM payroll_periods now JOIN LATERAL (SELECT o.*,(o.pay_date,o.starts_on)>(now.pay_date,now.starts_on) AS later FROM payroll_periods o WHERE o.company_id=now.company_id AND o.id<>now.id AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM now.pay_date)) p ON TRUE JOIN hr_employees e ON e.id=ANY($2)
		WHERE now.id=$1 AND CASE WHEN p.later THEN EXISTS (SELECT 1 FROM payroll_runs r JOIN payroll_run_lines l ON l.run_id=r.id AND l.employee_id=e.id WHERE r.period_id=p.id AND r.status IN ('APPROVAL','POSTED'))
			ELSE p.status='OPEN' AND NOT EXISTS (SELECT 1 FROM payroll_runs r WHERE r.period_id=p.id AND r.status='POSTED') AND `+payrollEligibleEmployeeSQL+` AND EXISTS `+salaryOfPeriod+` END
		ORDER BY p.pay_date DESC,p.starts_on DESC`, run.PeriodID, ids); err != nil {
		return nil, err
	}
	var other RunError
	_, err = pgx.ForEachRow(rows, []any{&employee, &other.Period, &other.Later}, func() error {
		found := other
		basis[employee].Problem = &found
		return nil
	})
	return basis, err
}

// leftUnsettled finds employees e who left before period p of their company, and whose tax of the year
// in which it is paid was not settled: they were still paid like everybody when their last payroll was
// made. last is their latest line.
const leftUnsettled = `hr_employees e ON e.company_id=p.company_id AND e.termination_date<p.starts_on
	JOIN LATERAL (SELECT l.department_id,l.ptkp_code,l.breakdown->'Annual'->>'RuleID' AS rule FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' JOIN payroll_periods o ON o.id=r.period_id AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM p.pay_date) AND (o.pay_date,o.starts_on)<(p.pay_date,p.starts_on)
		WHERE l.employee_id=e.id ORDER BY o.pay_date DESC,o.starts_on DESC LIMIT 1) last ON last.rule IS NULL AND NOT EXISTS (SELECT 1 FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=EXTRACT(YEAR FROM p.pay_date))`

// settleLeavers adds a line for those who left without their year being settled, if they get tax back. A
// line cannot ask for money; they pay what is missing with their own return, and the page of the
// run names them.
func settleLeavers(ctx context.Context, tx pgx.Tx, run Run, rules Rules, policy Policy, lines *lineBatch) error {
	rows, err := tx.Query(ctx, `SELECT e.id,e.name,last.department_id,last.ptkp_code FROM payroll_periods p JOIN `+leftUnsettled+`
		WHERE p.id=$1 AND NOT EXISTS (SELECT 1 FROM payroll_adjustments a WHERE a.period_id=p.id AND a.employee_id=e.id) AND NOT EXISTS (SELECT 1 FROM payroll_thr t WHERE t.period_id=p.id AND t.employee_id=e.id) ORDER BY e.id`, run.PeriodID)
	if err != nil {
		return err
	}
	type leaver struct {
		ID           int64
		Name         string
		DepartmentID *int64
		PTKP         string
	}
	leavers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[leaver])
	if err != nil {
		return err
	}
	var ids []int64
	for _, l := range leavers {
		ids = append(ids, l.ID)
	}
	basis, err := loadAnnual(ctx, tx, run, ids, false)
	if errors.Is(err, ErrNoAnnualRules) {
		return nil // the others can be paid without them
	}
	if err != nil {
		return err
	}
	policy.RoundingUnit = 1 // tax that comes back is no wage
	for _, l := range leavers {
		result, err := Calculate(Input{EmployeeID: l.ID, PTKPCode: l.PTKP, LeaveDaysExact: "0", Annual: basis[l.ID]}, rules, policy)
		if err != nil {
			continue
		}
		if err := lines.add(run.ID, l.DepartmentID, result); err != nil {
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

// settledYear says whether the latest payroll of an employee in a year has settled its tax. Somebody who
// came back since is paid like everybody.
const settledYear = `SELECT COALESCE((SELECT l.breakdown->'Annual'->>'RuleID' IS NOT NULL FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.status IN ('APPROVAL','POSTED') JOIN payroll_periods p ON p.id=r.period_id WHERE l.employee_id=$1 AND EXTRACT(YEAR FROM p.pay_date)=$2 ORDER BY p.pay_date DESC,p.starts_on DESC LIMIT 1),FALSE)`

// SetOpening stores the opening figures of somebody, found by number.
func (r *Repository) SetOpening(ctx context.Context, companyID, actorID int64, employee string, in Opening) error {
	in.Source = strings.TrimSpace(in.Source)
	switch {
	case in.Year < 2000 || in.Year > 2200:
		return invalid("Isi tahun pajak", "Enter the tax year")
	case in.Months < 1 || in.Months > 12:
		return invalid("Jumlah bulan antara 1 dan 12", "The number of months is between 1 and 12")
	case in.Gross < 0 || in.Pension < 0 || in.Withheld < 0 || in.Pension+in.Withheld > in.Gross:
		return invalid("Iuran dan pajak tidak dapat melebihi penghasilan bruto", "Contributions and tax cannot exceed the gross income")
	case in.Source == "" || len(in.Source) > 200:
		return invalid("Sebutkan asal angkanya", "Say where the figures come from")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil { // runs that are calculated now
			return err
		}
		id, err := employeeByNumber(ctx, tx, companyID, employee)
		if err != nil {
			return err
		}
		if err := unsettled(ctx, tx, id, in.Year); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll_tax_openings(employee_id,tax_year,months,gross,pension,withheld,source,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT(employee_id,tax_year) DO UPDATE SET months=EXCLUDED.months,gross=EXCLUDED.gross,pension=EXCLUDED.pension,withheld=EXCLUDED.withheld,source=EXCLUDED.source,created_by=EXCLUDED.created_by,created_at=NOW()`,
			id, in.Year, in.Months, int64(in.Gross), int64(in.Pension), int64(in.Withheld), in.Source, actorID); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.tax_opening.set", "hr_employee", id, map[string]any{"year": in.Year, "months": in.Months, "source": in.Source})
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

// SettleElsewhere says that the tax of somebody's year was settled without Odyssey after they left. An
// empty reason takes that back.
func (r *Repository) SettleElsewhere(ctx context.Context, companyID, actorID, employeeID int64, year int, reason string) error {
	reason = strings.TrimSpace(reason)
	if len(reason) > 200 {
		return invalid("Alasannya terlalu panjang", "The reason is too long")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		if err := unsettled(ctx, tx, employeeID, year); err != nil {
			return err
		}
		if reason == "" {
			if _, err := tx.Exec(ctx, `DELETE FROM payroll_tax_settled WHERE employee_id=$1 AND tax_year=$2`, employeeID, year); err != nil {
				return err
			}
			return record(ctx, tx, companyID, actorID, "payroll.tax_year.reopened", "hr_employee", employeeID, map[string]any{"year": year})
		}
		tag, err := tx.Exec(ctx, `INSERT INTO payroll_tax_settled(employee_id,tax_year,reason,created_by) SELECT e.id,$3::int,$4,$5 FROM hr_employees e WHERE e.id=$2 AND e.company_id=$1 AND EXTRACT(YEAR FROM e.termination_date)<=$3::int ON CONFLICT(employee_id,tax_year) DO UPDATE SET reason=EXCLUDED.reason,created_by=EXCLUDED.created_by,created_at=NOW()`, companyID, employeeID, year, reason, actorID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Hanya untuk karyawan yang sudah berhenti", "Only for somebody who has left")
		}
		return record(ctx, tx, companyID, actorID, "payroll.tax_year.settled_elsewhere", "hr_employee", employeeID, map[string]any{"year": year, "reason": reason})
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
	Final                                      bool   // the year was settled
	Left                                       bool   // and nobody has settled it, if it is not Final
	Elsewhere                                  string // why it needs no settling here
	JobExpense, Net, PTKPAnnual, Taxable, Owed Money
}

// TaxYears lists the tax of a year by employee.
func (r *Repository) TaxYears(ctx context.Context, companyID int64, year int) ([]TaxYear, error) {
	rows, err := r.pool.Query(ctx, `WITH paid AS (
			SELECT l.employee_id,EXTRACT(MONTH FROM p.pay_date)::int AS month,COALESCE((l.breakdown->>'TaxableGross')::bigint,l.gross::bigint) AS gross,l.pph21::bigint AS tax,`+pensionOfLine+` AS pension,l.ptkp_code,l.breakdown->'Annual' AS annual,p.pay_date,p.starts_on
			FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.status='POSTED' JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=$2),
		sums AS (SELECT employee_id,COUNT(DISTINCT month) AS months,SUM(gross) AS gross,SUM(tax) AS tax,SUM(pension) AS pension FROM paid GROUP BY 1),
		latest AS (SELECT DISTINCT ON (employee_id) employee_id,ptkp_code,annual FROM paid ORDER BY employee_id,pay_date DESC,starts_on DESC)
		SELECT e.id,e.employee_number,e.name,e.tax_id,COALESCE(latest.ptkp_code,''),LEAST(COALESCE(s.months,0)+COALESCE(o.months,0),12)::bigint,(COALESCE(s.gross,0)+COALESCE(o.gross,0))::bigint,(COALESCE(s.pension,0)+COALESCE(o.pension,0))::bigint,(COALESCE(s.tax,0)+COALESCE(o.withheld,0))::bigint,
			o.employee_id IS NOT NULL,COALESCE(o.source,''),COALESCE((latest.annual->>'RuleID')::bigint,0)>0,COALESCE(EXTRACT(YEAR FROM e.termination_date)<=$2,FALSE),COALESCE((SELECT d.reason FROM payroll_tax_settled d WHERE d.employee_id=e.id AND d.tax_year=$2),''),
			COALESCE((latest.annual->>'JobExpense')::bigint,0),COALESCE((latest.annual->>'NetIncome')::bigint,0),COALESCE((latest.annual->>'PTKPAnnual')::bigint,0),COALESCE((latest.annual->>'TaxableIncome')::bigint,0),COALESCE((latest.annual->>'AnnualPPh21')::bigint,0)
		FROM hr_employees e LEFT JOIN sums s ON s.employee_id=e.id LEFT JOIN latest ON latest.employee_id=e.id LEFT JOIN payroll_tax_openings o ON o.employee_id=e.id AND o.tax_year=$2
		WHERE e.company_id=$1 AND (s.employee_id IS NOT NULL OR o.employee_id IS NOT NULL) ORDER BY e.name,e.id`, companyID, year)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TaxYear])
}

// lastTaxPeriod says whether a run on a pay day is the last tax period of employee d.
func lastTaxPeriod(d draftRow, payDate time.Time) bool {
	return d.Leaves || payDate.Month() == time.December
}
