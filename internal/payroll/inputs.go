package payroll

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// openInputs locks a period of a company, as a run that is calculated or submitted does, and
// refuses to change what goes into it once its run was submitted: nobody would be paid by it.
func openInputs(ctx context.Context, tx pgx.Tx, companyID, periodID int64) error {
	var open bool
	err := tx.QueryRow(ctx, `SELECT status='OPEN' FROM payroll_periods WHERE id=$2 AND company_id=$1 FOR UPDATE`, companyID, periodID).Scan(&open)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPeriodDone
	}
	if err != nil {
		return err
	}
	var submitted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_runs WHERE period_id=$1 AND status IN ('APPROVAL','POSTED'))`, periodID).Scan(&submitted); err != nil {
		return err
	}
	if !open || submitted {
		return invalid("Penggajian periode ini sudah diajukan; masukkan pada periode berikutnya", "The run of this period was submitted already; enter it in the next period")
	}
	return nil
}

func employeeByNumber(ctx context.Context, tx pgx.Tx, companyID int64, number string) (id int64, err error) {
	number, _, _ = strings.Cut(number, " · ") // as the list offers it
	err = tx.QueryRow(ctx, `SELECT id FROM hr_employees WHERE company_id=$1 AND LOWER(employee_number)=LOWER($2)`, companyID, strings.TrimSpace(number)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = invalid("Tidak ada karyawan dengan nomor ini", "No employee has this number")
	}
	return id, err
}

// mustBePaid refuses an entry for somebody whom the run of a period does not pay: it would be lost.
func mustBePaid(ctx context.Context, tx pgx.Tx, periodID, employeeID int64) error {
	var paid bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_periods p JOIN hr_employees e ON e.id=$2 AND `+payrollEligibleEmployeeSQL+` JOIN LATERAL `+salaryOfPeriod+` c ON TRUE WHERE p.id=$1)`, periodID, employeeID).Scan(&paid); err != nil {
		return err
	}
	if !paid {
		return invalid("Karyawan ini tidak dibayar pada periode ini: ia sudah berhenti, belum mulai, atau belum mempunyai gaji", "This employee is not paid in this period: they have left, not begun, or have no salary")
	}
	return nil
}

// usableComponent returns the kind of a component that is offered.
func usableComponent(ctx context.Context, tx pgx.Tx, companyID, id int64) (kind string, err error) {
	err = tx.QueryRow(ctx, `SELECT kind FROM payroll_components WHERE id=$2 AND company_id=$1 AND is_active AND kind IN ('EARNING','DEDUCTION')`, companyID, id).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		err = invalid("Pilih komponennya", "Choose the component")
	}
	return kind, err
}

func positive(amount Money) error {
	if amount <= 0 {
		return invalid("Isi jumlah di atas nol; jenis komponennya menentukan tambah atau potong", "Enter an amount above zero; the kind of the component says whether it is added or deducted")
	}
	return nil
}

// LastYear is the tax year before that of the run.
func (d Detail) LastYear() int { return d.PayDate.Year() - 1 }

// AddAdjustment pays or deducts something once, in a period. An addition below zero takes pay away that
// was not earned, such as for days before somebody began: unlike a deduction it is not taxed.
func (r *Repository) AddAdjustment(ctx context.Context, companyID, actorID, periodID int64, employee string, componentID int64, amount Money, reason string) error {
	reason = strings.TrimSpace(reason)
	if amount == 0 {
		return positive(amount)
	}
	if reason == "" || len(reason) > 200 {
		return invalid("Tulis alasannya", "Say why")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := openInputs(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		employeeID, err := employeeByNumber(ctx, tx, companyID, employee)
		if err != nil {
			return err
		}
		if err := mustBePaid(ctx, tx, periodID, employeeID); err != nil {
			return err
		}
		kind, err := usableComponent(ctx, tx, companyID, componentID)
		if err != nil {
			return err
		}
		if kind == KindDeduction && amount < 0 {
			return positive(amount)
		}
		var id int64
		err = tx.QueryRow(ctx, `INSERT INTO payroll_adjustments(employee_id,period_id,component_id,amount,reason,created_by) SELECT $1,$2,$3,$4,$5,$6
			WHERE NOT EXISTS (SELECT 1 FROM payroll_adjustments WHERE employee_id=$1 AND period_id=$2 AND component_id=$3 AND amount=$4 AND reason=$5) RETURNING id`, employeeID, periodID, componentID, int64(amount), reason, actorID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid("Sudah ada yang persis sama; bila memang dua kali, bedakan alasannya", "There is one exactly like it already; if it is meant twice, give another reason")
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.adjustment.added", "payroll_adjustment", id, map[string]any{"employee_id": employeeID, "period_id": periodID, "component_id": componentID, "reason": reason})
	})
}

// RemoveAdjustment takes a one-off back before its run is submitted.
func (r *Repository) RemoveAdjustment(ctx context.Context, companyID, actorID, periodID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := openInputs(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll_adjustments WHERE id=$1 AND period_id=$2`, id, periodID); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.adjustment.removed", "payroll_adjustment", id, map[string]any{"period_id": periodID})
	})
}

// SetTHR sets the holiday allowance of somebody in a period; zero takes it back.
func (r *Repository) SetTHR(ctx context.Context, companyID, actorID, periodID int64, employee string, amount Money) error {
	if amount < 0 {
		return invalid("Jumlah tidak boleh negatif", "The amount cannot be negative")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := openInputs(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		id, err := employeeByNumber(ctx, tx, companyID, employee)
		if err != nil {
			return err
		}
		if amount == 0 {
			_, err = tx.Exec(ctx, `DELETE FROM payroll_thr WHERE employee_id=$1 AND period_id=$2`, id, periodID)
		} else if err = mustBePaid(ctx, tx, periodID, id); err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO payroll_thr(employee_id,period_id,amount,service_months) SELECT e.id,p.id,$3,`+serviceMonths+` FROM hr_employees e, payroll_periods p, LATERAL (SELECT p.pay_date AS day) served WHERE e.id=$1 AND p.id=$2
				ON CONFLICT(employee_id,period_id) DO UPDATE SET amount=EXCLUDED.amount`, id, periodID, int64(amount))
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.thr.set", "payroll_period", periodID, map[string]any{"employee_id": id})
	})
}

// serviceMonths are the whole months that employee e has worked by served.day.
const serviceMonths = `GREATEST((EXTRACT(YEAR FROM AGE(served.day,e.hire_date))*12+EXTRACT(MONTH FROM AGE(served.day,e.hire_date)))::int,0)`

// ProposeTHR fills in the holiday allowance of everybody who has worked a month by the holiday and
// has none in that year: a month of salary with the additions that count for BPJS, or a twelfth of
// it for each month of the first year.
func (r *Repository) ProposeTHR(ctx context.Context, companyID, actorID, periodID int64, holiday time.Time) (count int, err error) {
	if holiday.IsZero() {
		return 0, invalid("Isi tanggal hari raya", "Enter the day of the holiday")
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := openInputs(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		var near bool
		if err := tx.QueryRow(ctx, `SELECT $2::date BETWEEN pay_date-62 AND pay_date+62 FROM payroll_periods WHERE id=$1`, periodID, holiday).Scan(&near); err != nil {
			return err
		}
		if !near {
			return invalid("Hari raya itu jauh dari hari pembayaran periode ini", "That holiday is far from the pay day of this period")
		}
		rows, err := tx.Query(ctx, `SELECT e.id,`+serviceMonths+`,(c.base_salary+COALESCE((SELECT SUM(rc.amount) FROM payroll_recurring_components rc JOIN payroll_components pc ON pc.id=rc.component_id AND pc.kind='EARNING' AND pc.bpjs_base
				WHERE rc.assignment_id=c.id AND rc.effective_from<=LEAST(p.pay_date,p.ends_on) AND (rc.effective_to IS NULL OR rc.effective_to>=LEAST(p.pay_date,p.ends_on))),0))::bigint
			FROM payroll_periods p JOIN hr_employees e ON e.company_id=p.company_id AND `+payrollEligibleEmployeeSQL+` JOIN LATERAL `+salaryOfPeriod+` c ON TRUE CROSS JOIN (SELECT $3::date AS day) served
			WHERE p.id=$2 AND p.company_id=$1 AND (e.termination_date IS NULL OR e.termination_date>=$3::date)
				AND NOT EXISTS (SELECT 1 FROM payroll_thr t JOIN payroll_periods o ON o.id=t.period_id WHERE t.employee_id=e.id AND EXTRACT(YEAR FROM o.pay_date)=EXTRACT(YEAR FROM p.pay_date))`, companyID, periodID, holiday)
		if err != nil {
			return err
		}
		type person struct{ ID, Months, Pay int64 }
		people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[person])
		if err != nil {
			return err
		}
		for _, p := range people {
			amount := THRAmount(Money(p.Pay), p.Months)
			if amount <= 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payroll_thr(employee_id,period_id,amount,service_months) VALUES($1,$2,$3,$4)`, p.ID, periodID, int64(amount), p.Months); err != nil {
				return err
			}
			count++
		}
		return record(ctx, tx, companyID, actorID, "payroll.thr.proposed", "payroll_period", periodID, map[string]any{"holiday": holiday.Format(time.DateOnly), "employees": count})
	})
	return count, err
}

// Recurring is an addition or deduction that somebody has every month.
type Recurring struct {
	ID                            int64
	Number, Name, Component, Kind string
	Amount                        Money
	From                          time.Time
	Until                         *time.Time
}

// ListRecurring lists what holds today or later, for employees whose name or number contains
// search.
func (r *Repository) ListRecurring(ctx context.Context, companyID int64, search string) ([]Recurring, error) {
	rows, err := r.pool.Query(ctx, `SELECT rc.id,e.employee_number,e.name,pc.name,pc.kind,rc.amount::bigint,rc.effective_from,rc.effective_to
		FROM payroll_recurring_components rc JOIN payroll_components pc ON pc.id=rc.component_id JOIN payroll_compensation_assignments ca ON ca.id=rc.assignment_id JOIN hr_employees e ON e.id=ca.employee_id
		WHERE e.company_id=$1 AND pc.kind IN ('EARNING','DEDUCTION') AND (rc.effective_to IS NULL OR rc.effective_to>=CURRENT_DATE) AND ($2='' OR STRPOS(LOWER(e.name||' '||e.employee_number),LOWER($2))>0)
		ORDER BY e.name,e.id,pc.code,rc.effective_from LIMIT 501`, companyID, strings.TrimSpace(search))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Recurring])
}

// AddRecurring gives somebody an addition or deduction every month from a day on. It belongs to the
// salary, so it is stored with each salary that holds then.
func (r *Repository) AddRecurring(ctx context.Context, companyID, actorID int64, employee string, componentID int64, amount Money, from time.Time, until *time.Time) error {
	if err := positive(amount); err != nil {
		return err
	}
	if from.IsZero() || until != nil && until.Before(from) {
		return invalid("Isi tanggal mulai; tanggal akhir tidak boleh sebelumnya", "Enter the first day; the last day cannot be before it")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		id, err := employeeByNumber(ctx, tx, companyID, employee)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM hr_employees WHERE id=$1 FOR NO KEY UPDATE`, id); err != nil {
			return err
		}
		if _, err := usableComponent(ctx, tx, companyID, componentID); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_recurring_components rc JOIN payroll_compensation_assignments ca ON ca.id=rc.assignment_id WHERE ca.employee_id=$1 AND rc.component_id=$2
			AND rc.effective_from<=COALESCE($4::date,'infinity') AND (rc.effective_to IS NULL OR rc.effective_to>=$3::date))`, id, componentID, from, until).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return invalid("Karyawan ini sudah mempunyai komponen itu pada waktu tersebut; akhiri dahulu yang lama", "This employee has that component then already; end the old one first")
		}
		tag, err := tx.Exec(ctx, `INSERT INTO payroll_recurring_components(assignment_id,component_id,amount,effective_from,effective_to)
			SELECT ca.id,$2,$5,GREATEST(ca.effective_from,$3::date),LEAST(ca.effective_to,$4::date) FROM payroll_compensation_assignments ca
			WHERE ca.employee_id=$1 AND ca.effective_from<=COALESCE($4::date,'infinity') AND (ca.effective_to IS NULL OR ca.effective_to>=$3::date)`, id, componentID, from, until, int64(amount))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return invalid("Karyawan ini belum mempunyai gaji sejak tanggal itu; isi dahulu di halaman karyawan", "This employee has no salary since that day; enter it on the employee's page first")
		}
		return record(ctx, tx, companyID, actorID, "payroll.recurring.added", "hr_employee", id, map[string]any{"component_id": componentID, "from": from.Format(time.DateOnly)})
	})
}

// EndRecurring ends an addition or deduction after a day. A change of salary splits it into rows
// that follow each other with the same amount; those belong to it, and nothing else does.
func (r *Repository) EndRecurring(ctx context.Context, companyID, actorID, id int64, last time.Time) error {
	if last.IsZero() {
		return invalid("Isi hari terakhirnya", "Enter its last day")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var employeeID, componentID int64
		if err := tx.QueryRow(ctx, `SELECT ca.employee_id,rc.component_id FROM payroll_recurring_components rc JOIN payroll_compensation_assignments ca ON ca.id=rc.assignment_id JOIN hr_employees e ON e.id=ca.employee_id WHERE rc.id=$2 AND e.company_id=$1 FOR NO KEY UPDATE OF e`, companyID, id).Scan(&employeeID, &componentID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH RECURSIVE every AS (SELECT rc.id,rc.effective_from,rc.effective_to,rc.amount FROM payroll_recurring_components rc JOIN payroll_compensation_assignments ca ON ca.id=rc.assignment_id WHERE ca.employee_id=$1 AND rc.component_id=$2),
			same AS (SELECT * FROM every WHERE id=$3 UNION SELECT e.* FROM every e JOIN same s ON e.amount=s.amount AND (e.effective_from=s.effective_to+1 OR e.effective_to=s.effective_from-1))
			SELECT id FROM same`, employeeID, componentID, id)
		if err != nil {
			return err
		}
		same, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll_recurring_components WHERE id=ANY($1) AND effective_from>$2::date`, same, last); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_recurring_components SET effective_to=$2::date WHERE id=ANY($1) AND effective_from<=$2::date AND (effective_to IS NULL OR effective_to>$2::date)`, same, last); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.recurring.ended", "hr_employee", employeeID, map[string]any{"component_id": componentID, "last_day": last.Format(time.DateOnly)})
	})
}

// Detail is everything about a run.
type Detail struct {
	Run
	From, Until time.Time
	Approval    string // of the request, while the run waits for it
	Remark      string // why it was rejected or reversed
	RemarkBy    string
	Payment     *Payment
	Stays       Money // deductions without an account, which a payment does not settle
	Banks       []BankAccount
	Journal     string
	Lines       []Line
	More        bool
	Total       Line
	Adjustments []Adjustment
	THRs        []THR
	Unpaid      []string // employees without a salary for the pay day
	Inactive    []string // employees who are not active and have no last day
	Married     []string // or otherwise with another PTKP status than earlier in the year
	Waiting     []string // overtime that was approved after the run was submitted
	Returned    []string // people whom this run does not pay, and who get tax of the year back with it
	Short       []string // people whose tax was more than their pay
	LeftOpen    int      // people whose tax of the year before nobody has settled
	Unsettled   []string // people whose tax of the year this run would settle, and cannot
	NoBank      []string // employees who are not in the file for the bank
	Late        []string // overtime that HR could not approve, because the run of its period was posted
	Components  []Component
	People      []string
	Problem     error  // what stands in the way of posting
	Figures     string // identifies what the lines say
}

// Line is what somebody gets.
type Line struct {
	Number, Name, Department                                                                string
	Base, Allowances, Overtime, THR, Adjustments, Gross, BPJS, Tax, Deducted, Net, Employer Money
	PayslipID                                                                               int64
	Sent                                                                                    bool
	Annual                                                                                  bool // the tax of the year was settled
}

// Adjustment is a one-off of a period.
type Adjustment struct {
	ID                                    int64
	Number, Name, Component, Kind, Reason string
	Amount                                Money
}

// THR is somebody's holiday allowance in a period.
type THR struct {
	Number, Name string
	Amount       Money
	Months       int64
}

func names(rows pgx.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if len(list) == 101 { // the lists that ask for that many
		list[100] = "…"
	}
	return list, err
}

// OvertimeTooLate is what HR says of overtime that it could not approve, because the payroll of
// that day was posted.
const OvertimeTooLate = "payroll already posted"

const lineLimit = 200

// Detail reads a run; the lines are of employees whose name or number contains search.
func (r *Repository) Detail(ctx context.Context, companyID, runID int64, search string) (d Detail, err error) {
	if d.Run, err = r.GetRun(ctx, runID); err != nil {
		return d, err
	}
	if d.CompanyID != companyID {
		return d, pgx.ErrNoRows
	}
	if err := r.pool.QueryRow(ctx, `SELECT p.starts_on,p.ends_on,COALESCE((SELECT status FROM approval_requests WHERE id=r.approval_request_id),''),COALESCE((SELECT note FROM payroll_run_events WHERE run_id=r.id ORDER BY id DESC LIMIT 1),''),COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM payroll_run_events v JOIN users u ON u.id=v.actor_id WHERE v.run_id=r.id ORDER BY v.id DESC LIMIT 1),''),COALESCE((SELECT number::text FROM journal_entries WHERE id=r.journal_entry_id),'')
		FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.id=$1`, runID).Scan(&d.From, &d.Until, &d.Approval, &d.Remark, &d.RemarkBy, &d.Journal); err != nil {
		return d, err
	}
	// Before the lines: if they change in between, submitting what this page shows is refused.
	if d.Figures, err = figures(ctx, r.pool, runID); err != nil {
		return d, err
	}
	rows, err := r.pool.Query(ctx, `SELECT e.employee_number,e.name,COALESCE(hd.name,''),l.base_salary::bigint,l.allowances::bigint,l.overtime::bigint,l.thr::bigint,COALESCE((l.breakdown->>'Adjustments')::bigint,0),l.gross::bigint,l.employee_bpjs::bigint,l.pph21::bigint,l.other_deductions::bigint,l.net_pay::bigint,l.employer_bpjs::bigint,COALESCE(s.id,0),s.delivered_at IS NOT NULL,l.breakdown->'Annual'->>'RuleID' IS NOT NULL
		FROM payroll_run_lines l JOIN hr_employees e ON e.id=l.employee_id LEFT JOIN hr_departments hd ON hd.id=l.department_id LEFT JOIN payroll_payslips s ON s.run_line_id=l.id
		WHERE l.run_id=$1 AND ($2='' OR STRPOS(LOWER(e.name||' '||e.employee_number),LOWER($2))>0) ORDER BY e.name,e.id LIMIT $3`, runID, strings.TrimSpace(search), lineLimit+1)
	if err != nil {
		return d, err
	}
	if d.Lines, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Line]); err != nil {
		return d, err
	}
	if d.More = len(d.Lines) > lineLimit; d.More {
		d.Lines = d.Lines[:lineLimit]
	}
	t := &d.Total
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*)::text,COALESCE(SUM(base_salary),0)::bigint,COALESCE(SUM(allowances),0)::bigint,COALESCE(SUM(overtime),0)::bigint,COALESCE(SUM(thr),0)::bigint,COALESCE(SUM((breakdown->>'Adjustments')::bigint),0)::bigint,COALESCE(SUM(gross),0)::bigint,COALESCE(SUM(employee_bpjs),0)::bigint,COALESCE(SUM(pph21),0)::bigint,COALESCE(SUM(other_deductions),0)::bigint,COALESCE(SUM(net_pay),0)::bigint,COALESCE(SUM(employer_bpjs),0)::bigint FROM payroll_run_lines WHERE run_id=$1`, runID).
		Scan(&t.Number, &t.Base, &t.Allowances, &t.Overtime, &t.THR, &t.Adjustments, &t.Gross, &t.BPJS, &t.Tax, &t.Deducted, &t.Net, &t.Employer); err != nil {
		return d, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT a.id,e.employee_number,e.name,pc.name,pc.kind,a.reason,a.amount::bigint FROM payroll_adjustments a JOIN hr_employees e ON e.id=a.employee_id JOIN payroll_components pc ON pc.id=a.component_id WHERE a.period_id=$1 ORDER BY e.name,a.id`, d.PeriodID); err != nil {
		return d, err
	}
	if d.Adjustments, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Adjustment]); err != nil {
		return d, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT e.employee_number,e.name,t.amount::bigint,t.service_months FROM payroll_thr t JOIN hr_employees e ON e.id=t.employee_id WHERE t.period_id=$1 ORDER BY e.name,e.id`, d.PeriodID); err != nil {
		return d, err
	}
	if d.THRs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[THR]); err != nil {
		return d, err
	}
	if d.Unpaid, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_periods p JOIN hr_employees e ON e.company_id=p.company_id AND `+payrollEligibleEmployeeSQL+` WHERE p.id=$1 AND p.company_id=$2 AND NOT EXISTS `+salaryOfPeriod+` ORDER BY e.name LIMIT 101`, d.PeriodID, companyID)); err != nil {
		return d, err
	}
	if d.Inactive, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_periods p JOIN hr_employees e ON e.company_id=p.company_id AND e.status<>'ACTIVE' AND e.termination_date IS NULL AND e.hire_date<=p.ends_on WHERE p.id=$1 AND p.company_id=$2 ORDER BY e.name LIMIT 101`, d.PeriodID, companyID)); err != nil {
		return d, err
	}
	if d.Married, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name||' · '||before.ptkp_code||' → '||l.ptkp_code FROM payroll_run_lines l JOIN payroll_periods p ON p.id=$1 AND p.company_id=$2 JOIN hr_employees e ON e.id=l.employee_id
			JOIN LATERAL (SELECT o.ptkp_code FROM payroll_run_lines o JOIN payroll_runs r ON r.id=o.run_id AND r.status='POSTED' JOIN payroll_periods q ON q.id=r.period_id AND EXTRACT(YEAR FROM q.pay_date)=EXTRACT(YEAR FROM p.pay_date) AND (q.pay_date,q.starts_on)<(p.pay_date,p.starts_on) WHERE o.employee_id=l.employee_id ORDER BY q.pay_date,q.starts_on LIMIT 1) before ON before.ptkp_code<>l.ptkp_code
			WHERE l.run_id=$3 ORDER BY e.name LIMIT 101`, d.PeriodID, companyID, runID)); err != nil {
		return d, err
	}
	if d.Waiting, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name||' · '||h.worked_on||' · '||h.minutes||' min' FROM payroll_periods p JOIN hr_overtime_requests h ON h.company_id=p.company_id AND h.status='PENDING' AND h.worked_on BETWEEN p.starts_on AND p.ends_on JOIN hr_employees e ON e.id=h.employee_id JOIN approval_requests a ON a.id=h.approval_request_id AND a.status='APPROVED'
			WHERE p.id=$1 AND p.company_id=$2 ORDER BY h.worked_on,e.name LIMIT 101`, d.PeriodID, companyID)); err != nil {
		return d, err
	}
	if d.Returned, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_run_lines l JOIN payroll_periods p ON p.id=$1 AND p.company_id=$2 JOIN hr_employees e ON e.id=l.employee_id AND l.base_salary=0 AND l.net_pay>0 AND l.breakdown->'Annual'->>'RuleID' IS NOT NULL WHERE l.run_id=$3 ORDER BY e.name LIMIT 101`, d.PeriodID, companyID, runID)); err != nil {
		return d, err
	}
	if err = r.pool.QueryRow(ctx, yearsLeftOpen, companyID, d.PayDate).Scan(&d.LeftOpen); err != nil {
		return d, err
	}
	if d.Short, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name||' · Rp '||(l.breakdown->>'Short') FROM payroll_run_lines l JOIN payroll_periods p ON p.id=$1 AND p.company_id=$2 JOIN hr_employees e ON e.id=l.employee_id WHERE l.run_id=$3 AND (l.breakdown->>'Short')::bigint>0 ORDER BY e.name LIMIT 101`, d.PeriodID, companyID, runID)); err != nil {
		return d, err
	}
	if d.Unsettled, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_periods p JOIN `+notSettled+` WHERE p.id=$1 AND p.company_id=$2 AND NOT EXISTS (SELECT 1 FROM payroll_run_lines l WHERE l.run_id=$3 AND l.employee_id=e.id) ORDER BY e.name LIMIT 101`, d.PeriodID, companyID, runID)); err != nil {
		return d, err
	}
	if d.NoBank, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN hr_employees e ON e.id=l.employee_id LEFT JOIN LATERAL `+bankOnPayDay+` c ON TRUE
			WHERE r.period_id=$1 AND r.company_id=$2 AND l.net_pay>0 AND (COALESCE(c.bank_code,'')='' OR COALESCE(c.bank_account_number,'')='') ORDER BY e.name LIMIT 101`, d.PeriodID, companyID)); err != nil {
		return d, err
	}
	// Each is on the page of one run: the first that was not submitted when it was decided.
	if d.Late, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name||' · '||h.worked_on||' · '||h.minutes||' min' FROM payroll_periods now JOIN hr_overtime_requests h ON h.company_id=now.company_id AND h.status='REJECTED' AND h.apply_error=$3 JOIN hr_employees e ON e.id=h.employee_id
			WHERE now.id=$1 AND now.company_id=$2 AND h.worked_on<now.starts_on AND h.decided_at>(SELECT MAX(r.submitted_at) FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id WHERE r.company_id=now.company_id AND p.starts_on<now.starts_on)
				AND h.decided_at<COALESCE((SELECT MAX(r.submitted_at) FROM payroll_runs r WHERE r.period_id=now.id),'infinity') ORDER BY h.worked_on,e.name LIMIT 101`, d.PeriodID, companyID, OvertimeTooLate)); err != nil {
		return d, err
	}
	if d.People, err = names(r.pool.Query(ctx, `SELECT e.employee_number||' · '||e.name FROM payroll_periods p JOIN hr_employees e ON e.company_id=p.company_id AND `+payrollEligibleEmployeeSQL+` WHERE p.id=$1 AND p.company_id=$2 ORDER BY e.name LIMIT 2000`, d.PeriodID, companyID)); err != nil {
		return d, err
	}
	if d.Status == StatusPosted {
		var paid Payment
		err := r.pool.QueryRow(ctx, `SELECT y.paid_on,b.name||' · '||b.account_number,y.amount::bigint,COALESCE(NULLIF(u.name,''),u.email) FROM payroll_payments y JOIN bank_accounts b ON b.id=y.bank_account_id JOIN users u ON u.id=y.created_by WHERE y.run_id=$1 AND y.undone_at IS NULL`, runID).Scan(&paid.Day, &paid.Bank, &paid.Amount, &paid.By)
		if err == nil {
			d.Payment = &paid
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
		if err := r.pool.QueryRow(ctx, `SELECT (COALESCE(SUM(l.other_deductions),0)-COALESCE((SELECT SUM(x.amount) FROM payroll_run_deductions x JOIN payroll_run_lines y ON y.id=x.run_line_id JOIN payroll_components c ON c.id=x.component_id AND c.account_id IS NOT NULL WHERE y.run_id=$1),0))::bigint FROM payroll_run_lines l WHERE l.run_id=$1`, runID).Scan(&d.Stays); err != nil {
			return d, err
		}
		if d.Banks, err = r.BankAccounts(ctx, companyID); err != nil {
			return d, err
		}
	}
	if d.Status == StatusDraft || d.Status == StatusApproval {
		_, _, d.Problem = accounting(ctx, r.pool, d.Run)
	}
	all, err := r.Components(ctx, companyID)
	for _, component := range all {
		if component.Active {
			d.Components = append(d.Components, component)
		}
	}
	return d, err
}
