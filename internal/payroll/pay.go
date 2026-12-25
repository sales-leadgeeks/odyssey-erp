package payroll

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// paymentModule is where the journals of payments come from.
const paymentModule = "PAYROLL.PAYMENT"

var (
	// ErrPaid refuses to pay or reverse a run that was paid.
	ErrPaid = errors.New("payroll: the run was paid")
	// ErrYearSettled refuses to reverse a run that the tax of a year was calculated with.
	ErrYearSettled = errors.New("payroll: a later run settled the tax of the year with this one")
)

func init() {
	shared.RegisterUserSafeMessage(ErrPaid, "Penggajian ini tercatat sudah dibayar; batalkan dahulu pembayarannya bila keliru / This payroll is recorded as paid; undo the payment first if that is a mistake")
	shared.RegisterUserSafeMessage(ErrYearSettled, "Penggajian sesudahnya menghitung PPh 21 dengan penggajian ini; batalkan yang itu dahulu / A later payroll calculated PPh 21 with this one; reverse that one first")
}

// BankAccount is an account that a run can be paid from.
type BankAccount struct {
	ID   int64
	Name string
}

// Payment is what was paid out for a run.
type Payment struct {
	Day    time.Time
	Bank   string
	Amount Money
	By     string
}

// BankAccounts lists the accounts in rupiah that a company can pay from.
func (r *Repository) BankAccounts(ctx context.Context, companyID int64) ([]BankAccount, error) {
	rows, err := r.pool.Query(ctx, `SELECT b.id,b.name||' · '||b.account_number FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id AND a.is_active WHERE b.company_id=$1 AND b.is_active AND b.currency='IDR' ORDER BY b.name,b.id`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[BankAccount])
}

// openPeriod returns the accounting period that a day can be posted to.
func openPeriod(ctx context.Context, q rowQuerier, day time.Time) (id int64, err error) {
	err = q.QueryRow(ctx, `SELECT p.id FROM periods p WHERE p.start_date<=$1::date AND p.end_date>=$1::date AND p.status='OPEN' AND NOT EXISTS (SELECT 1 FROM accounting_periods ap WHERE ap.period_id=p.id AND ap.status='HARD_CLOSED') ORDER BY p.id DESC LIMIT 1`, day).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = invalid("Tidak ada periode akuntansi yang terbuka untuk "+day.Format(time.DateOnly), "No accounting period is open for "+day.Format(time.DateOnly))
	}
	return id, err
}

// creditedPayable is the account for payroll payable of the settings of company $1, if the journal of
// run $3 has credited it with what is paid. Runs of earlier releases do not say which one they used.
const creditedPayable = `(SELECT m.account_id FROM payroll_account_mappings m JOIN payroll_runs r ON r.id=$3 WHERE m.company_id=$1 AND m.mapping_type='PAYROLL_PAYABLE' AND (SELECT SUM(l.credit) FROM journal_lines l WHERE l.je_id=r.journal_entry_id AND l.account_id=m.account_id)>=(SELECT SUM(x.net_pay) FROM payroll_run_lines x WHERE x.run_id=r.id))`

// lockPosted locks a posted run of a company, and says whether it was paid.
func lockPosted(ctx context.Context, tx pgx.Tx, companyID, runID int64) (run Run, paid bool, err error) {
	var status string
	if err = tx.QueryRow(ctx, `SELECT status FROM payroll_runs WHERE id=$2 AND company_id=$1 FOR UPDATE`, companyID, runID).Scan(&status); err != nil {
		return run, false, err
	}
	if status != StatusPosted {
		return run, false, ErrInvalidState
	}
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_payments WHERE run_id=$1 AND undone_at IS NULL)`, runID).Scan(&paid); err != nil {
		return run, false, err
	}
	run, err = getRun(ctx, tx, runID)
	return run, paid, err
}

func paymentID(run Run, payment int64) uuid.UUID {
	return uuid.NewSHA1(run.RunUUID, fmt.Appendf(nil, "payment:%d", payment))
}

// Pay implements Store: what the run owes to the employees leaves the bank account.
func (r *Repository) Pay(ctx context.Context, companyID, actorID, runID, bankAccountID int64, day time.Time, ledger JournalPoster) error {
	if day.IsZero() || day.After(shared.BusinessToday()) {
		return invalid("Isi hari uangnya keluar, paling lambat hari ini", "Enter the day on which the money left, today at the latest")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		run, paid, err := lockPosted(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		if paid {
			return ErrPaid
		}
		if run.NetPay <= 0 {
			return invalid("Tidak ada yang harus dibayar", "There is nothing to pay")
		}
		var bank, payable int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT b.gl_account_id FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id AND a.is_active WHERE b.id=$2 AND b.company_id=$1 AND b.is_active AND b.currency='IDR'),0),
			COALESCE((SELECT payable_account_id FROM payroll_payment_batches WHERE run_id=$3),`+creditedPayable+`,0)`, companyID, bankAccountID, runID).Scan(&bank, &payable); err != nil {
			return err
		}
		switch {
		case bank == 0:
			return invalid("Pilih rekening bank dalam rupiah", "Choose a bank account in rupiah")
		case payable == 0:
			return invalid("Jurnal penggajian ini memakai akun utang gaji lain daripada pengaturan sekarang; pilih kembali akun itu di pengaturan, catat pembayarannya, lalu ubah lagi", "The journal of this payroll used another account for payroll payable than the settings name now; choose that one again in the settings, record the payment, and change it back")
		}
		period, err := openPeriod(ctx, tx, day)
		if err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO payroll_payments(run_id,bank_account_id,paid_on,amount,created_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, runID, bankAccountID, day, int64(run.NetPay), actorID).Scan(&id); err != nil {
			return err
		}
		if _, err := ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: companyID, PeriodID: period, Date: day, SourceModule: paymentModule, SourceID: paymentID(run, id), Memo: "Payroll payment " + run.PeriodCode, PostedBy: actorID,
			Lines: []journals.PostingLineInput{{AccountID: payable, Debit: float64(run.NetPay), CompanyID: &companyID}, {AccountID: bank, Credit: float64(run.NetPay), CompanyID: &companyID}}}); err != nil {
			return err
		}
		if err := batchIs(ctx, tx, runID, "PAID"); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.paid", "payroll_run", runID, map[string]any{"day": day.Format(time.DateOnly), "bank_account_id": bankAccountID, "amount": int64(run.NetPay)})
	})
}

func batchIs(ctx context.Context, tx pgx.Tx, runID int64, status string) error {
	_, err := tx.Exec(ctx, `UPDATE payroll_payment_batches SET status=$2 WHERE run_id=$1`, runID, status)
	return err
}

func reasonOf(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" || len(reason) > 500 {
		return "", invalid("Tulis alasannya", "Say why")
	}
	return reason, nil
}

// UndoPayment implements Store: a payment that was recorded by mistake.
func (r *Repository) UndoPayment(ctx context.Context, companyID, actorID, runID int64, reason string, ledger JournalPoster) error {
	reason, err := reasonOf(reason)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		run, _, err := lockPosted(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		var id int64
		err = tx.QueryRow(ctx, `UPDATE payroll_payments SET undone_by=$2,undone_at=NOW(),undone_reason=$3 WHERE run_id=$1 AND undone_at IS NULL RETURNING id`, runID, actorID, reason).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidState
		}
		if err != nil {
			return err
		}
		if err := takeBack(ctx, tx, ledger, companyID, actorID, shared.BusinessToday(), paymentModule, paymentID(run, id), "Payroll payment "+run.PeriodCode+" undone: "+reason); err != nil {
			return err
		}
		if err := batchIs(ctx, tx, runID, "READY"); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.payment_undone", "payroll_run", runID, map[string]any{"reason": reason})
	})
}

// takeBack reverses the journal of a document on a day.
func takeBack(ctx context.Context, tx pgx.Tx, ledger JournalPoster, companyID, actorID int64, day time.Time, module string, source uuid.UUID, memo string) error {
	period, err := openPeriod(ctx, tx, day)
	if err != nil {
		return err
	}
	_, err = ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: companyID, SourceModule: module, SourceID: source, PeriodID: period, Date: day, Memo: memo, PostedBy: actorID})
	if errors.Is(err, accountingshared.ErrJournalNotFound) {
		return invalid("Jurnalnya tidak ditemukan; hubungi bagian akuntansi", "Its journal was not found; ask accounting")
	}
	return err
}

// BackToDraft implements Store: a run that was approved and cannot be posted, because its books are
// closed or an account is gone. It can be corrected, or its period let go.
func (r *Repository) BackToDraft(ctx context.Context, companyID, actorID, runID int64, reason string) error {
	reason, err := reasonOf(reason)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var request int64
		err := tx.QueryRow(ctx, `UPDATE payroll_runs r SET status='DRAFT',approval_request_id=NULL,submitted_at=NULL,updated_at=NOW() FROM approval_requests q WHERE r.id=$2 AND r.company_id=$1 AND r.status='APPROVAL' AND q.id=r.approval_request_id AND q.status='APPROVED' RETURNING q.id`, companyID, runID).Scan(&request)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidState
		}
		if err != nil {
			return err
		}
		// Whoever approved it has nothing left to do.
		if _, err := tx.Exec(ctx, `UPDATE approval_requests SET applied_at=NOW() WHERE id=$1 AND applied_at IS NULL`, request); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll_run_events(run_id,event_type,actor_id,note) VALUES($1,'REJECTED',$2,$3)`, runID, actorID, reason); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.back_to_draft", "payroll_run", runID, map[string]any{"reason": reason})
	})
}

// Reverse implements Store: a posted run that was wrong. Its period can be calculated anew.
func (r *Repository) Reverse(ctx context.Context, companyID, actorID, runID int64, reason string, ledger JournalPoster) error {
	reason, err := reasonOf(reason)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Runs that are calculated now read this one.
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		run, paid, err := lockPosted(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		if paid {
			return ErrPaid
		}
		var settled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll_run_lines l JOIN payroll_runs r ON r.id=l.run_id AND r.company_id=$1 AND r.id<>$2 AND r.status IN ('APPROVAL','POSTED') JOIN payroll_periods p ON p.id=r.period_id AND EXTRACT(YEAR FROM p.pay_date)=EXTRACT(YEAR FROM $3::date) AND (p.pay_date,p.starts_on)>(SELECT o.pay_date,o.starts_on FROM payroll_periods o WHERE o.id=$4)
			WHERE (l.breakdown->'Annual'->>'RuleID' IS NOT NULL OR DATE_TRUNC('month',p.pay_date::timestamp)=DATE_TRUNC('month',$3::timestamp)) AND l.employee_id IN (SELECT employee_id FROM payroll_run_lines WHERE run_id=$2))`, companyID, runID, run.PayDate, run.PeriodID).Scan(&settled); err != nil {
			return err
		}
		if settled {
			return ErrYearSettled
		}
		// A run is posted on its pay day, which can be next month: before that there is nothing to
		// take back.
		day := shared.BusinessToday()
		if run.PayDate.After(day) {
			day = run.PayDate
		}
		if err := takeBack(ctx, tx, ledger, companyID, actorID, day, "PAYROLL", run.RunUUID, "Payroll "+run.PeriodCode+" reversed: "+reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_runs SET status='REVERSED',updated_at=NOW() WHERE id=$1`, runID); err != nil {
			return err
		}
		if err := batchIs(ctx, tx, runID, "CANCELLED"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll_periods SET status='OPEN',updated_at=NOW() WHERE id=$1`, run.PeriodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll_run_events(run_id,event_type,actor_id,note) VALUES($1,'REVERSED',$2,$3)`, runID, actorID, reason); err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, "payroll.reversed", "payroll_run", runID, map[string]any{"period": run.PeriodCode, "reason": reason})
	})
}

// Pay records that a run was paid out from a bank account.
func (s *Service) Pay(ctx context.Context, companyID, actorID, runID, bankAccountID int64, day time.Time) error {
	return s.store.Pay(ctx, companyID, actorID, runID, bankAccountID, day, s.ledger)
}

// UndoPayment takes the record of a payment back.
func (s *Service) UndoPayment(ctx context.Context, companyID, actorID, runID int64, reason string) error {
	return s.store.UndoPayment(ctx, companyID, actorID, runID, reason, s.ledger)
}

// BackToDraft takes an approved run back that cannot be posted.
func (s *Service) BackToDraft(ctx context.Context, companyID, actorID, runID int64, reason string) error {
	return s.store.BackToDraft(ctx, companyID, actorID, runID, reason)
}

// Reverse takes a posted run back that was not paid.
func (s *Service) Reverse(ctx context.Context, companyID, actorID, runID int64, reason string) error {
	return s.store.Reverse(ctx, companyID, actorID, runID, reason, s.ledger)
}
