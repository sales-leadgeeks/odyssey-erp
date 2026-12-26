package payroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// regularRunUUID identifies the run of a period for the ledger. After earlier runs of it were
// reversed, the next is another one.
func regularRunUUID(companyID, periodID, reversed int64) uuid.UUID {
	name := fmt.Sprintf("payroll:regular:%d:%d", companyID, periodID)
	if reversed > 0 {
		name += fmt.Sprintf(":%d", reversed)
	}
	return uuid.NewSHA1(uuid.Nil, []byte(name))
}

func loadRules(ctx context.Context, tx pgx.Tx, run Run) (Rules, Policy, error) {
	rules := Rules{TaxVersionID: run.TaxRuleVersionID, BPJSVersionID: run.BPJSRuleVersionID, PTKPCategory: map[string]string{}, PTKPAnnual: map[string]Money{}}
	rows, err := tx.Query(ctx, `SELECT code,ter_category,annual_amount::bigint FROM payroll_ptkp_statuses WHERE rule_version_id=$1`, run.TaxRuleVersionID)
	if err != nil {
		return Rules{}, Policy{}, err
	}
	for rows.Next() {
		var code, category string
		var annual Money
		if err = rows.Scan(&code, &category, &annual); err != nil {
			rows.Close()
			return Rules{}, Policy{}, err
		}
		rules.PTKPCategory[code] = category
		rules.PTKPAnnual[code] = annual
	}
	rows.Close()
	rows, err = tx.Query(ctx, `SELECT category,lower_bound::bigint,upper_bound::bigint,rate_bps FROM payroll_ter_brackets WHERE rule_version_id=$1 ORDER BY category,lower_bound`, run.TaxRuleVersionID)
	if err != nil {
		return Rules{}, Policy{}, err
	}
	for rows.Next() {
		var b TERBracket
		if err = rows.Scan(&b.Category, &b.LowerBound, &b.UpperBound, &b.RateBPS); err != nil {
			rows.Close()
			return Rules{}, Policy{}, err
		}
		rules.TER = append(rules.TER, b)
	}
	rows.Close()
	rows, err = tx.Query(ctx, `SELECT program,employee_rate_bps,employer_rate_bps,COALESCE(wage_floor,0)::bigint,COALESCE(wage_cap,0)::bigint,employer_taxable FROM payroll_bpjs_rates WHERE rule_version_id=$1 AND (program<>'JKK' OR risk_class=(SELECT jkk_risk_class FROM payroll_company_policies WHERE id=$2))`, run.BPJSRuleVersionID, run.PolicyID)
	if err != nil {
		return Rules{}, Policy{}, err
	}
	for rows.Next() {
		var b BPJSRule
		if err = rows.Scan(&b.Program, &b.EmployeeRateBPS, &b.EmployerRateBPS, &b.WageFloor, &b.WageCap, &b.EmployerTaxable); err != nil {
			rows.Close()
			return Rules{}, Policy{}, err
		}
		rules.BPJS = append(rules.BPJS, b)
	}
	rows.Close()
	var policy Policy
	err = tx.QueryRow(ctx, `SELECT id,overtime_divisor,first_hour_multiplier_bps,subsequent_hour_multiplier_bps,rounding_unit,overtime_with_allowances,COALESCE(rest_hours,0),COALESCE(rest_first_bps,0),COALESCE(rest_next_bps,0),COALESCE(rest_later_bps,0) FROM payroll_company_policies WHERE id=$1`, run.PolicyID).Scan(&policy.VersionID, &policy.OvertimeDivisor, &policy.FirstHourMultiplierBPS, &policy.SubsequentHourMultiplierBPS, &policy.RoundingUnit, &policy.OvertimeWithAllowances, &policy.RestHours, &policy.RestFirstBPS, &policy.RestNextBPS, &policy.RestLaterBPS)
	return rules, policy, err
}

func (r *Repository) GetRun(ctx context.Context, companyID, id int64) (Run, error) {
	return getRun(ctx, r.pool, companyID, id)
}

func getRun(ctx context.Context, q rowQuerier, companyID, id int64) (Run, error) {
	query := `SELECT r.id,r.run_uuid,r.company_id,r.period_id,r.run_type,r.tax_rule_version_id,r.bpjs_rule_version_id,r.company_policy_id,r.status,r.approval_request_id,r.journal_entry_id,r.created_by,r.created_at,p.code,p.pay_date,COALESCE(SUM(l.gross),0)::bigint,COALESCE(SUM(l.net_pay),0)::bigint FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id LEFT JOIN payroll_run_lines l ON l.run_id=r.id WHERE r.id=$1 AND r.company_id=$2 GROUP BY r.id,p.code,p.pay_date`
	var run Run
	err := q.QueryRow(ctx, query, id, companyID).Scan(&run.ID, &run.RunUUID, &run.CompanyID, &run.PeriodID, &run.RunType, &run.TaxRuleVersionID, &run.BPJSRuleVersionID, &run.PolicyID, &run.Status, &run.ApprovalRequestID, &run.JournalEntryID, &run.CreatedBy, &run.CreatedAt, &run.PeriodCode, &run.PayDate, &run.Gross, &run.NetPay)
	return run, err
}

func (r *Repository) ListRuns(ctx context.Context, companyID int64) ([]Run, error) {
	rows, err := r.pool.Query(ctx, `SELECT r.id,r.run_uuid,r.company_id,r.period_id,r.run_type,r.status,r.created_by,r.created_at,p.code,p.pay_date,COALESCE(SUM(l.gross),0)::bigint,COALESCE(SUM(l.net_pay),0)::bigint FROM payroll_runs r JOIN payroll_periods p ON p.id=r.period_id LEFT JOIN payroll_run_lines l ON l.run_id=r.id WHERE r.company_id=$1 GROUP BY r.id,p.code,p.pay_date ORDER BY r.created_at DESC`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var x Run
		if err = rows.Scan(&x.ID, &x.RunUUID, &x.CompanyID, &x.PeriodID, &x.RunType, &x.Status, &x.CreatedBy, &x.CreatedAt, &x.PeriodCode, &x.PayDate, &x.Gross, &x.NetPay); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (r *Repository) ResetRejected(ctx context.Context, companyID, runID, actorID int64, note string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE payroll_runs SET status='DRAFT',approval_request_id=NULL,submitted_at=NULL,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND status='APPROVAL'`, runID, companyID)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrInvalidState
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO payroll_run_events(run_id,event_type,actor_id,note) VALUES($1,'REJECTED',$2,$3)`, runID, actorID, note); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *Repository) PendingPayslips(ctx context.Context, runID int64) ([]RunLine, error) {
	return payslips(ctx, r.pool, runID)
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// payslips lists those that were not delivered yet, of a run or of all. A short list could consist of
// addresses that do not work, and the others would never have their turn.
func payslips(ctx context.Context, q querier, runID int64) ([]RunLine, error) {
	rows, err := q.Query(ctx, `SELECT l.id,ps.id,l.run_id,l.employee_id,e.name,e.email,e.user_id,m.user_id,l.department_id,l.cost_center_id,p.code,r.company_id FROM payroll_run_lines l JOIN payroll_payslips ps ON ps.run_line_id=l.id JOIN payroll_runs r ON r.id=l.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN hr_employees e ON e.id=l.employee_id LEFT JOIN hr_employees m ON m.id=e.manager_id WHERE ps.delivered_at IS NULL AND r.status<>'REVERSED' AND ($1=0 OR l.run_id=$1) ORDER BY ps.id LIMIT 20000`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunLine
	for rows.Next() {
		var x RunLine
		if err = rows.Scan(&x.ID, &x.PayslipID, &x.RunID, &x.EmployeeID, &x.EmployeeName, &x.Email, &x.UserID, &x.ManagerUserID, &x.DepartmentID, &x.CostCenterID, &x.PeriodCode, &x.CompanyID); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (r *Repository) Payslip(ctx context.Context, companyID, payslipID, actorID int64, payrollStaff bool) (RunLine, error) {
	var x RunLine
	var raw []byte
	err := r.pool.QueryRow(ctx, `SELECT l.id,ps.id,l.run_id,l.employee_id,e.name,e.email,e.user_id,m.user_id,l.department_id,l.cost_center_id,p.code,l.breakdown,r.status='REVERSED' FROM payroll_payslips ps JOIN payroll_run_lines l ON l.id=ps.run_line_id JOIN payroll_runs r ON r.id=l.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN hr_employees e ON e.id=l.employee_id LEFT JOIN hr_employees m ON m.id=e.manager_id WHERE ps.id=$1 AND r.company_id=$4 AND ($3 OR e.user_id=$2 OR m.user_id=$2)`, payslipID, actorID, payrollStaff, companyID).Scan(&x.ID, &x.PayslipID, &x.RunID, &x.EmployeeID, &x.EmployeeName, &x.Email, &x.UserID, &x.ManagerUserID, &x.DepartmentID, &x.CostCenterID, &x.PeriodCode, &raw, &x.Reversed)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunLine{}, ErrUnauthorized
	}
	if err != nil {
		return RunLine{}, err
	}
	err = json.Unmarshal(raw, &x.Result)
	return x, err
}

func (r *Repository) PaymentInstructions(ctx context.Context, companyID, runID int64) ([]PaymentInstruction, error) {
	rows, err := r.pool.Query(ctx, `SELECT e.employee_number,e.name,c.bank_code,c.bank_account_number,c.bank_account_name,l.net_pay::bigint FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN hr_employees e ON e.id=l.employee_id JOIN LATERAL `+bankOnPayDay+` c ON TRUE WHERE l.run_id=$1 AND r.company_id=$2 ORDER BY e.employee_number`, runID, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaymentInstruction
	for rows.Next() {
		var x PaymentInstruction
		if err = rows.Scan(&x.EmployeeNumber, &x.EmployeeName, &x.BankCode, &x.AccountNumber, &x.AccountName, &x.Amount); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// CompanyOfPayslip implements PayslipStore. It returns nothing but the company.
func (r *Repository) CompanyOfPayslip(ctx context.Context, payslipID int64) (companyID int64, err error) {
	err = r.pool.QueryRow(ctx, `SELECT r.company_id FROM payroll_payslips ps JOIN payroll_run_lines l ON l.id=ps.run_line_id JOIN payroll_runs r ON r.id=l.run_id WHERE ps.id=$1`, payslipID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrPayslipNotFound
	}
	return companyID, err
}

// payslipDeliveryIdleTimeout bounds how long the payslip delivery transaction
// may sit idle (open, holding the row lock) while the email is rendered and
// sent. It is just above the 3-minute payroll:payslip_email task timeout set by
// the producers (cmd/odyssey, cmd/worker), so a healthy delivery is never cut
// off and an orphaned session is terminated by PostgreSQL soon after.
const payslipDeliveryIdleTimeout = 4 * time.Minute

// DeliverPayslipOnce implements PayslipStore with a row lock held for the
// duration of deliver.
//
// The undelivered payslip row is locked with FOR UPDATE OF ps SKIP LOCKED, so a
// concurrent duplicate delivery skips immediately instead of waiting, and
// delivered_at is written in the same transaction only after deliver returns
// nil. Any error from deliver or from the update rolls the transaction back,
// releasing the lock with delivered_at still NULL so the task can retry.
//
// Delivery is at-least-once: if the process or the database connection fails
// after the SMTP server accepted the message and before COMMIT, the retry sends
// the payslip again. The window is bounded by the mail dial/I-O deadlines and
// the task timeout.
//
// The transaction is idle while deliver runs, and the task holds exactly one
// pool connection for its whole duration (every statement uses tx). The
// transaction sets its own transaction-local
// idle_in_transaction_session_timeout (payslipDeliveryIdleTimeout), just above
// the 3-minute task timeout the producers set, so it never depends on the
// server-wide setting and PostgreSQL still terminates an orphaned session
// (and releases the row lock) if the worker host is lost mid-send.
func (r *Repository) DeliverPayslipOnce(ctx context.Context, companyID, payslipID int64, deliver func(context.Context, PayslipRecord) error) (delivered bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin payslip delivery: %w", err)
	}
	// Rollback after a successful Commit is a no-op.
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err = tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`, fmt.Sprintf("%dms", payslipDeliveryIdleTimeout.Milliseconds())); err != nil {
		return false, fmt.Errorf("bound payslip delivery idle timeout: %w", err)
	}

	var record PayslipRecord
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT ps.id,l.id,l.run_id,l.employee_id,e.name,e.email,e.user_id,m.user_id,l.department_id,l.cost_center_id,l.breakdown,p.code FROM payroll_payslips ps JOIN payroll_run_lines l ON l.id=ps.run_line_id JOIN payroll_runs r ON r.id=l.run_id JOIN payroll_periods p ON p.id=r.period_id JOIN hr_employees e ON e.id=l.employee_id LEFT JOIN hr_employees m ON m.id=e.manager_id WHERE ps.id=$1 AND r.company_id=$2 AND ps.delivered_at IS NULL AND r.status<>'REVERSED' FOR UPDATE OF ps SKIP LOCKED`, payslipID, companyID).Scan(&record.ID, &record.Line.ID, &record.Line.RunID, &record.Line.EmployeeID, &record.Line.EmployeeName, &record.Line.Email, &record.Line.UserID, &record.Line.ManagerUserID, &record.Line.DepartmentID, &record.Line.CostCenterID, &raw, &record.PeriodCode)
	if errors.Is(err, pgx.ErrNoRows) {
		var deliveredAt *time.Time
		probeErr := tx.QueryRow(ctx, `SELECT ps.delivered_at FROM payroll_payslips ps JOIN payroll_run_lines l ON l.id=ps.run_line_id JOIN payroll_runs r ON r.id=l.run_id WHERE ps.id=$1 AND r.company_id=$2`, payslipID, companyID).Scan(&deliveredAt)
		if errors.Is(probeErr, pgx.ErrNoRows) {
			return false, ErrPayslipNotFound
		}
		if probeErr != nil {
			return false, fmt.Errorf("probe payslip %d: %w", payslipID, probeErr)
		}
		// Already delivered, locked by another in-flight delivery, or of a run that was reversed.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock payslip %d: %w", payslipID, err)
	}
	if err = json.Unmarshal(raw, &record.Line.Result); err != nil {
		return false, fmt.Errorf("decode payslip %d breakdown: %w", payslipID, err)
	}

	if err = deliver(ctx, record); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE payroll_payslips SET delivered_at=NOW() WHERE id=$1`, payslipID); err != nil {
		return false, fmt.Errorf("mark payslip %d delivered: %w", payslipID, err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit payslip %d delivery: %w", payslipID, err)
	}
	return true, nil
}
