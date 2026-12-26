package payroll

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// CreateDraft makes the run of an open period; there is one.
func (r *Repository) CreateDraft(ctx context.Context, companyID, periodID, actorID int64) (Run, error) {
	var id int64
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		run := Run{CompanyID: companyID, PeriodID: periodID}
		err := tx.QueryRow(ctx, `SELECT code,pay_date FROM payroll_periods WHERE id=$2 AND company_id=$1 AND status='OPEN' FOR UPDATE`, companyID, periodID).Scan(&run.PeriodCode, &run.PayDate)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPeriodDone
		}
		if err != nil {
			return err
		}
		var exists, overlaps bool
		var reversed int64
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_runs WHERE period_id=$1 AND status<>'REVERSED'),(SELECT COUNT(*) FROM payroll_runs WHERE period_id=$1 AND status='REVERSED'),
			EXISTS (SELECT 1 FROM payroll_periods p JOIN payroll_periods o ON o.company_id=p.company_id AND o.id<>p.id AND o.starts_on<=p.ends_on AND o.ends_on>=p.starts_on JOIN payroll_runs r ON r.period_id=o.id AND r.status<>'REVERSED' WHERE p.id=$1)`, periodID).Scan(&exists, &reversed, &overlaps); err != nil {
			return err
		}
		switch {
		case exists:
			return ErrRunExists
		case overlaps: // earlier releases could make such periods
			return ErrPeriodOverlap
		}
		if run.TaxRuleVersionID, run.BPJSRuleVersionID, run.PolicyID, err = versions(ctx, tx, companyID, run.PayDate); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO payroll_runs(run_uuid,company_id,period_id,tax_rule_version_id,bpjs_rule_version_id,company_policy_id,created_by) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			regularRunUUID(companyID, periodID, reversed), companyID, periodID, run.TaxRuleVersionID, run.BPJSRuleVersionID, run.PolicyID, actorID).Scan(&id)
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.created", "payroll_run", id, map[string]any{"period": run.PeriodCode})
	})
	if err != nil {
		return Run{}, err
	}
	return r.GetRun(ctx, companyID, id)
}

func record(ctx context.Context, tx pgx.Tx, companyID, actorID int64, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: entity, EntityID: fmt.Sprint(id), Meta: meta})
}

// Discard deletes a draft. One that was rejected stays, with the reason.
func (r *Repository) Discard(ctx context.Context, companyID, runID, actorID int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockDraft(ctx, tx, companyID, runID); err != nil {
			return err
		}
		run, err := getRun(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		var rejected bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_run_events WHERE run_id=$1)`, runID).Scan(&rejected); err != nil {
			return err
		}
		if rejected {
			return ErrWasSubmitted
		}
		if err := clearLines(ctx, tx, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll_runs WHERE id=$1`, runID); err != nil {
			return err
		}
		return record(ctx, tx, run.CompanyID, actorID, "payroll.discarded", "payroll_run", runID, map[string]any{"period": run.PeriodCode})
	})
}

// Submit implements Store. The run is locked first, so that pressing twice makes
// one request, and calculated once more. It is submitted only if that gives the figures that whoever
// submits it has seen: seen is what the page said of them.
func (r *Repository) Submit(ctx context.Context, companyID, runID int64, seen string, submit func(pgx.Tx, Run) (int64, error)) error {
	changed := false
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockDraft(ctx, tx, companyID, runID); err != nil {
			return err
		}
		if err := calculate(ctx, tx, companyID, runID); err != nil {
			return err
		}
		now, err := figures(ctx, tx, runID)
		if err != nil {
			return err
		}
		if changed = now != seen; changed {
			return nil // the new figures are kept
		}
		run, err := getRun(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		if run.Gross <= 0 {
			return ErrNobody
		}
		// Better now than after somebody has approved it.
		if _, _, err := accounting(ctx, tx, run); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_runs SET status='APPROVAL',submitted_at=NOW(),updated_at=NOW() WHERE id=$1`, runID); err != nil {
			return err
		}
		requestID, err := submit(tx, run)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE payroll_runs SET approval_request_id=$2 WHERE id=$1`, runID, requestID)
		return err
	})
	if err == nil && changed {
		return ErrFiguresChanged
	}
	return err
}

// accounting returns where a run is posted, or what is missing for it.
func accounting(ctx context.Context, q rowQuerier, run Run) (m AccountMappings, period int64, err error) {
	if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(account_id) FILTER(WHERE mapping_type='SALARY_EXPENSE'),0),COALESCE(MAX(account_id) FILTER(WHERE mapping_type='EMPLOYER_BPJS_EXPENSE'),0),COALESCE(MAX(account_id) FILTER(WHERE mapping_type='PAYROLL_PAYABLE'),0),COALESCE(MAX(account_id) FILTER(WHERE mapping_type='PPH21_PAYABLE'),0),COALESCE(MAX(account_id) FILTER(WHERE mapping_type='BPJS_PAYABLE'),0),
		COALESCE((SELECT p.id FROM periods p WHERE p.id=ledger_period_of($1,$2::date) AND ledger_period_status(p.id,ARRAY[$1::bigint])<>'LOCKED'),0) FROM payroll_account_mappings WHERE company_id=$1`, run.CompanyID, run.PayDate).
		Scan(&m.SalaryExpense, &m.EmployerBPJSExpense, &m.PayrollPayable, &m.PPh21Payable, &m.BPJSPayable, &period); err != nil {
		return m, 0, err
	}
	switch {
	case m.SalaryExpense == 0 || m.EmployerBPJSExpense == 0 || m.PayrollPayable == 0 || m.PPh21Payable == 0 || m.BPJSPayable == 0:
		return m, period, ErrNoAccounts
	case period == 0:
		return m, period, ErrNoAccountingPeriod
	}
	return m, period, nil
}

// Post implements Store. Journal, status, bank batch and payslips are one transaction: half
// of them would leave a run that nobody can finish.
func (r *Repository) Post(ctx context.Context, companyID, runID int64, journal func(pgx.Tx, Posting) (int64, error)) (Run, []RunLine, error) {
	var lines []RunLine
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM payroll_runs WHERE id=$1 AND company_id=$2 FOR UPDATE`, runID, companyID).Scan(&status); err != nil || status == StatusPosted {
			return err
		}
		if status != StatusApproval {
			return ErrInvalidState
		}
		run, err := getRun(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		posting := Posting{Run: run}
		if posting.Groups, err = postingGroups(ctx, tx, run); err != nil {
			return err
		}
		// An earlier release posted the journal on its own and could stop after it. The books of
		// that month may be closed since; nothing is posted to them any more.
		var entry, payable int64
		var amount Money
		err = tx.QueryRow(ctx, `SELECT s.je_id,(SELECT COALESCE(SUM(l.credit),0) FROM journal_lines l WHERE l.je_id=s.je_id)::bigint FROM source_links s WHERE s.module='PAYROLL' AND s.ref_id=$1`, run.RunUUID).Scan(&entry, &amount)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if posting.Accounts, posting.PeriodID, err = accounting(ctx, tx, run); err != nil {
				return err
			}
			if entry, err = journal(tx, posting); err != nil {
				return err
			}
			payable = posting.Accounts.PayrollPayable
		case err != nil:
			return err
		case amount != posting.total():
			return ErrOtherJournal
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll_payment_batches(run_id,instruction_count,total_amount,payable_account_id) SELECT $1,COUNT(*) FILTER (WHERE net_pay>0),SUM(net_pay),NULLIF($2::bigint,0) FROM payroll_run_lines WHERE run_id=$1 ON CONFLICT(run_id) DO NOTHING`, runID, payable); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll_payslips(run_line_id,document_key,checksum) SELECT id,'payroll/'||run_id||'/'||employee_id||'.pdf',md5(breakdown::text) FROM payroll_run_lines WHERE run_id=$1 ON CONFLICT(run_line_id) DO NOTHING`, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_periods SET status='CLOSED',updated_at=NOW() WHERE id=(SELECT period_id FROM payroll_runs WHERE id=$1)`, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_runs SET status='POSTED',journal_entry_id=$2,posted_at=NOW(),updated_at=NOW() WHERE id=$1`, runID, entry); err != nil {
			return err
		}
		lines, err = payslips(ctx, tx, runID)
		return err
	})
	if err != nil {
		return Run{}, nil, err
	}
	run, err := r.GetRun(ctx, companyID, runID)
	return run, lines, err
}

func postingGroups(ctx context.Context, tx pgx.Tx, run Run) ([]PostingGroup, error) {
	const places = `FROM payroll_run_lines l LEFT JOIN hr_departments hd ON hd.id=l.department_id LEFT JOIN departments ad ON ad.company_id=$2 AND ad.code=hd.code LEFT JOIN LATERAL (SELECT id FROM cost_centers WHERE company_id=$2 AND department_id=ad.id AND is_active ORDER BY id LIMIT 1) cc ON TRUE `
	rows, err := tx.Query(ctx, `SELECT ad.id,cc.id,SUM(l.employer_bpjs)::bigint,SUM(l.employee_bpjs)::bigint,SUM(l.pph21)::bigint,SUM(l.other_deductions)::bigint,SUM(l.net_pay)::bigint `+places+`WHERE l.run_id=$1 GROUP BY ad.id,cc.id ORDER BY ad.id NULLS FIRST,cc.id NULLS FIRST`, run.ID, run.CompanyID)
	if err != nil {
		return nil, err
	}
	groups, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (x PostingGroup, err error) {
		err = row.Scan(&x.DepartmentID, &x.CostCenterID, &x.EmployerBPJS, &x.EmployeeBPJS, &x.Tax, &x.OtherDeductions, &x.Net)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	// Deductions that are owed to somebody have an account.
	if rows, err = tx.Query(ctx, `SELECT COALESCE(ad.id,0),COALESCE(cc.id,0),c.account_id,SUM(d.amount)::bigint `+places+`JOIN payroll_run_deductions d ON d.run_line_id=l.id JOIN payroll_components c ON c.id=d.component_id AND c.account_id IS NOT NULL WHERE l.run_id=$1 GROUP BY 1,2,3 ORDER BY 1,2,3`, run.ID, run.CompanyID); err != nil {
		return nil, err
	}
	var department, costCenter int64
	var part Withheld
	_, err = pgx.ForEachRow(rows, []any{&department, &costCenter, &part.AccountID, &part.Amount}, func() error {
		for i := range groups {
			if idOf(groups[i].DepartmentID) == department && idOf(groups[i].CostCenterID) == costCenter {
				groups[i].Withheld = append(groups[i].Withheld, part)
			}
		}
		return nil
	})
	return groups, err
}

func idOf(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}
