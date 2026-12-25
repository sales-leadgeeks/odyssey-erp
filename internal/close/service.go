package close

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/integrity"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// auditPort records a transition in the transaction that makes it.
type auditPort interface {
	RecordTx(ctx context.Context, tx pgx.Tx, log shared.AuditLog) error
}

// Service orchestrates accounting period lifecycle and close runs.
type Service struct {
	repo  *Repository
	audit auditPort
	now   func() time.Time
}

// SetAuditLogger makes every period and run transition leave an audit record.
func (s *Service) SetAuditLogger(audit auditPort) { s.audit = audit }

func (s *Service) recordPeriod(ctx context.Context, tx pgx.Tx, action string, period Period, to PeriodStatus, in TransitionInput) error {
	return s.record(ctx, tx, action, in.ActorID, "period", period.ID, map[string]any{
		"from": period.Status, "to": to, "period_id": period.ID, "company_id": in.CompanyID, "close_run_id": in.RunID, "reason": in.Reason,
	})
}

func (s *Service) record(ctx context.Context, tx pgx.Tx, action string, actorID int64, entity string, id int64, meta map[string]any) error {
	if s.audit == nil {
		return nil
	}
	return s.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: actorID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta, At: s.now()})
}

// NewService constructs a Service instance.
func NewService(repo *Repository) *Service {
	registerMessages()
	return &Service{
		repo: repo,
		now:  time.Now,
	}
}

// WithNow overrides the clock for deterministic tests.
func (s *Service) WithNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// ListPeriods returns paginated periods for the specified company.
func (s *Service) ListPeriods(ctx context.Context, companyID int64, limit, offset int) ([]Period, error) {
	return s.repo.ListPeriods(ctx, companyID, limit, offset)
}

// CreatePeriod inserts a new period after validating overlap.
func (s *Service) CreatePeriod(ctx context.Context, in CreatePeriodInput) (Period, error) {
	if err := in.Validate(); err != nil {
		return Period{}, err
	}
	conflict, err := s.repo.PeriodRangeConflict(ctx, in.CompanyID, in.StartDate, in.EndDate)
	if err != nil {
		return Period{}, err
	}
	if conflict {
		return Period{}, ErrPeriodOverlap
	}
	var period Period
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var e error
		if period, e = s.repo.InsertPeriod(ctx, tx, in); e != nil {
			return e
		}
		if in.ActorID == 0 {
			return nil
		}
		return s.record(ctx, tx, "period.create", in.ActorID, "period", period.ID, map[string]any{"to": period.Status, "period_id": period.ID, "company_id": in.CompanyID, "name": in.Name})
	})
	if err != nil {
		return Period{}, err
	}
	return period, nil
}

// DeletePeriod takes back a month that was added by mistake: an open one that nothing refers to.
func (s *Service) DeletePeriod(ctx context.Context, companyID, id, actorID int64) error {
	// It waits for postings that are under way, and has to see them then.
	return s.repo.withTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		period, err := s.repo.LoadPeriodForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if period.CompanyID != companyID {
			return ErrPeriodNotFound
		}
		if period.Status != PeriodStatusOpen {
			return ErrPeriodInUse
		}
		if err := s.repo.DeletePeriod(ctx, tx, period); err != nil {
			return err
		}
		return s.record(ctx, tx, "period.delete", actorID, "period", id, map[string]any{"company_id": companyID, "name": period.Name, "start_date": period.StartDate.Format(time.DateOnly), "end_date": period.EndDate.Format(time.DateOnly)})
	})
}

// Problems lists the entries of a month that need attention before it can be closed for good.
func (s *Service) Problems(ctx context.Context, companyID int64, period Period) ([]integrity.Problem, error) {
	return integrity.Check(ctx, s.repo.pool, companyID, period.PeriodID)
}

// Findings lists them one by one, whatever the state of the month is.
func (s *Service) Findings(ctx context.Context, companyID, id int64) (Period, []integrity.Finding, error) {
	period, err := s.GetPeriod(ctx, companyID, id)
	if err != nil {
		return Period{}, nil, err
	}
	findings, err := integrity.Findings(ctx, s.repo.pool, companyID, period.PeriodID)
	return period, findings, err
}

// AcceptEntries leaves the findings of a month as they are that somebody has chosen, and says why. Some
// entries cannot be corrected: what is wrong with them is also what keeps them from being voided or
// reversed. It returns how many were accepted; those that somebody dealt with meanwhile are not.
func (s *Service) AcceptEntries(ctx context.Context, in AcceptInput) (int, error) {
	if in.ActorID == 0 {
		return 0, errors.New("close: actor required")
	}
	if in.Reason = strings.TrimSpace(in.Reason); in.Reason == "" {
		return 0, ErrReasonRequired
	}
	var accepted []string
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		period, err := s.repo.LoadPeriodForUpdate(ctx, tx, in.PeriodID)
		if err != nil {
			return err
		}
		if period.CompanyID != in.CompanyID {
			return ErrPeriodNotFound
		}
		accepted, err = integrity.Accept(ctx, tx, in.CompanyID, period.PeriodID, in.ActorID, in.Reason, in.Findings)
		if err != nil {
			return err
		}
		if len(accepted) == 0 {
			return ErrNothingAccepted
		}
		return s.record(ctx, tx, "period.accept_entries", in.ActorID, "period", period.ID, map[string]any{"period_id": period.ID, "company_id": in.CompanyID, "reason": in.Reason, "entries": accepted})
	})
	return len(accepted), err
}

// StartCloseRun creates a new close run for a period and seeds default checklist items.
func (s *Service) StartCloseRun(ctx context.Context, in StartCloseRunInput) (CloseRun, error) {
	if in.CompanyID == 0 || in.PeriodID == 0 || in.ActorID == 0 {
		return CloseRun{}, errors.New("close: company, period, and actor are required")
	}
	var run CloseRun
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		period, err := s.repo.LoadPeriodForUpdate(ctx, tx, in.PeriodID)
		if err != nil {
			return err
		}
		if period.CompanyID != in.CompanyID {
			return ErrPeriodNotFound
		}
		if period.Status == PeriodStatusHardClosed {
			return ErrPeriodHardClosed
		}
		active, err := s.repo.PeriodHasActiveRun(ctx, tx, period.ID)
		if err != nil {
			return err
		}
		if active {
			return ErrActiveRunExists
		}
		run, err = s.repo.InsertCloseRun(ctx, tx, in)
		if err != nil {
			return err
		}
		items, err := s.repo.InsertChecklistItems(ctx, tx, run.ID, defaultChecklist)
		if err != nil {
			return err
		}
		run.Checklist = items
		return s.record(ctx, tx, "close_run.start", in.ActorID, "close_run", run.ID, map[string]any{"period_id": period.ID, "company_id": in.CompanyID, "notes": in.Notes})
	})
	if err != nil {
		return CloseRun{}, err
	}
	return run, nil
}

// GetCloseRun returns a run of the company with checklist details.
func (s *Service) GetCloseRun(ctx context.Context, companyID, id int64) (CloseRun, error) {
	run, err := s.repo.LoadCloseRunWithChecklist(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return CloseRun{}, ErrRunNotFound
	}
	if err != nil {
		return CloseRun{}, err
	}
	if run.CompanyID != companyID {
		return CloseRun{}, ErrRunNotFound
	}
	return run, nil
}

// GetPeriod returns a period of the company, or one no company owns.
func (s *Service) GetPeriod(ctx context.Context, companyID, id int64) (Period, error) {
	period, err := s.repo.LoadPeriod(ctx, id)
	if err != nil {
		return Period{}, err
	}
	if period.CompanyID != 0 && period.CompanyID != companyID {
		return Period{}, ErrPeriodNotFound
	}
	return period, nil
}

// lockRun locks a run and then its period, the order every transition uses.
func (s *Service) lockRun(ctx context.Context, tx pgx.Tx, companyID, runID int64) (CloseRun, Period, error) {
	run, err := s.repo.LoadCloseRunForUpdate(ctx, tx, runID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && run.CompanyID != companyID) {
		return CloseRun{}, Period{}, ErrRunNotFound
	}
	if err != nil {
		return CloseRun{}, Period{}, err
	}
	period, err := s.repo.LoadPeriodForUpdate(ctx, tx, run.PeriodID)
	if err == nil && period.CompanyID != 0 && period.CompanyID != companyID {
		err = ErrRunNotFound // the period was assigned to another company since
	}
	return run, period, err
}

// UpdateChecklist updates a checklist item status, automatically completing the run if applicable.
func (s *Service) UpdateChecklist(ctx context.Context, in ChecklistUpdateInput) (ChecklistItem, error) {
	if in.ItemID == 0 || in.ActorID == 0 {
		return ChecklistItem{}, errors.New("close: checklist item id and actor required")
	}
	if !isAllowedChecklistStatus(in.Status) {
		return ChecklistItem{}, ErrInvalidChecklistStatus
	}
	var item ChecklistItem
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		run, period, err := s.lockRun(ctx, tx, in.CompanyID, in.RunID)
		if err != nil {
			return err
		}
		runID, err := s.repo.LockChecklistItemRun(ctx, tx, in.ItemID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && runID != run.ID) {
			return ErrRunNotFound
		}
		if err != nil {
			return err
		}
		if run.Status == RunStatusCancelled || period.Status == PeriodStatusHardClosed {
			return ErrChecklistLocked
		}
		if item, err = s.repo.UpdateChecklistStatus(ctx, tx, in); err != nil {
			return err
		}
		done, err := s.repo.ChecklistCompletionState(ctx, tx, run.ID)
		if err != nil {
			return err
		}
		next := RunStatusInProgress
		if done {
			next = RunStatusCompleted
		}
		if next != run.Status {
			if err := s.repo.UpdateRunStatus(ctx, tx, run.ID, next); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, "close_run.checklist", in.ActorID, "close_run", run.ID, map[string]any{"item": item.Code, "status": in.Status, "comment": in.Comment, "company_id": in.CompanyID})
	})
	if err != nil {
		return ChecklistItem{}, err
	}
	return item, nil
}

// transition runs one period status change of a close run.
func (s *Service) transition(ctx context.Context, in TransitionInput, action string, to PeriodStatus, allowed func(context.Context, pgx.Tx, CloseRun, Period) error) (Period, error) {
	if in.ActorID == 0 {
		return Period{}, errors.New("close: actor required")
	}
	var periodID int64
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		run, period, err := s.lockRun(ctx, tx, in.CompanyID, in.RunID)
		if err != nil {
			return err
		}
		if run.Status == RunStatusCancelled {
			return ErrChecklistLocked
		}
		if err := allowed(ctx, tx, run, period); err != nil {
			return err
		}
		if err := s.repo.UpdatePeriodStatus(ctx, tx, period.ID, to, in.ActorID); err != nil {
			return err
		}
		periodID = period.ID
		return s.recordPeriod(ctx, tx, action, period, to, in)
	})
	if err != nil {
		return Period{}, err
	}
	return s.repo.LoadPeriod(ctx, periodID)
}

// SoftClose moves an OPEN period to SOFT_CLOSED. It never touches a period in
// any other state: on a hard-closed one it would reopen the ledger.
func (s *Service) SoftClose(ctx context.Context, in TransitionInput) (Period, error) {
	return s.transition(ctx, in, "period.soft_close", PeriodStatusSoftClosed, func(_ context.Context, _ pgx.Tx, _ CloseRun, period Period) error {
		switch period.Status {
		case PeriodStatusOpen:
			return nil
		case PeriodStatusHardClosed:
			return ErrPeriodHardClosed
		}
		return ErrPeriodTransition
	})
}

// Reopen returns a SOFT_CLOSED period to OPEN and says why. The checklist
// starts over, because what it signed off may now change. A hard close is final
// here.
func (s *Service) Reopen(ctx context.Context, in TransitionInput) (Period, error) {
	if in.Reason = strings.TrimSpace(in.Reason); in.Reason == "" {
		return Period{}, ErrReasonRequired
	}
	return s.transition(ctx, in, "period.reopen", PeriodStatusOpen, func(ctx context.Context, tx pgx.Tx, run CloseRun, period Period) error {
		switch period.Status {
		case PeriodStatusSoftClosed:
			// Two runs of one period are left from before starts excluded each
			// other. Withdrawing the sign-off withdraws it from all of them.
			others, err := s.repo.CancelOtherRuns(ctx, tx, period.ID, run.ID)
			if err != nil {
				return err
			}
			if others > 0 {
				if err := s.record(ctx, tx, "close_run.cancel", in.ActorID, "accounting_period", period.ID, map[string]any{"other_runs": others, "kept_run": run.ID, "reason": in.Reason, "company_id": in.CompanyID}); err != nil {
					return err
				}
			}
			if err := s.repo.ResetChecklist(ctx, tx, run.ID); err != nil {
				return err
			}
			return s.repo.UpdateRunStatus(ctx, tx, run.ID, RunStatusInProgress)
		case PeriodStatusHardClosed:
			return ErrPeriodHardClosed
		}
		return ErrPeriodTransition
	})
}

// HardClose locks the period and enforces checklist completion.
func (s *Service) HardClose(ctx context.Context, in TransitionInput) (Period, error) {
	return s.transition(ctx, in, "period.hard_close", PeriodStatusHardClosed, func(ctx context.Context, tx pgx.Tx, run CloseRun, period Period) error {
		if period.Status == PeriodStatusHardClosed {
			return ErrPeriodHardClosed
		}
		done, err := s.repo.ChecklistCompletionState(ctx, tx, run.ID)
		if err != nil {
			return err
		}
		if !done {
			return ErrChecklistIncomplete
		}
		problems, err := integrity.Check(ctx, tx, run.CompanyID, period.PeriodID)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			indonesian, english := integrity.Describe(problems)
			return shared.NewValidationError("", "Perbaiki dahulu jurnal bulan ini, atau terima dengan alasan. "+indonesian+" / Correct the entries of this month first, or accept them with a reason. "+english)
		}
		return s.repo.UpdateRunStatus(ctx, tx, run.ID, RunStatusCompleted)
	})
}

// CancelRun abandons a close that has not closed anything yet, so another can
// be started. A soft-closed period has to be reopened first.
func (s *Service) CancelRun(ctx context.Context, in TransitionInput) error {
	if in.ActorID == 0 {
		return errors.New("close: actor required")
	}
	if in.Reason = strings.TrimSpace(in.Reason); in.Reason == "" {
		return ErrReasonRequired
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		run, period, err := s.lockRun(ctx, tx, in.CompanyID, in.RunID)
		if err != nil {
			return err
		}
		if run.Status == RunStatusCancelled || period.Status != PeriodStatusOpen {
			return ErrRunNotCancellable
		}
		if err := s.repo.CancelRun(ctx, tx, in.CompanyID, run.ID, in.Reason); err != nil {
			return err
		}
		return s.record(ctx, tx, "close_run.cancel", in.ActorID, "close_run", run.ID, map[string]any{"from": run.Status, "to": RunStatusCancelled, "period_id": period.ID, "company_id": in.CompanyID, "reason": in.Reason})
	})
}

// EnsurePeriodOpenForPosting refuses a month of the ledger that one of the companies has closed for good,
// all of them if none is named, and one that nobody keeps.
func (s *Service) EnsurePeriodOpenForPosting(ctx context.Context, ledgerPeriodID int64, companies []int64) error {
	return ensureOpen(ctx, s.repo.queries, ledgerPeriodID, companies)
}

// EnsurePeriodOpenForPostingTx is EnsurePeriodOpenForPosting on the connection
// of the caller's transaction.
func (s *Service) EnsurePeriodOpenForPostingTx(ctx context.Context, tx pgx.Tx, ledgerPeriodID int64, companies []int64) error {
	return ensureOpen(ctx, sqlc.New(tx), ledgerPeriodID, companies)
}

func ensureOpen(ctx context.Context, queries *sqlc.Queries, ledgerPeriodID int64, companies []int64) error {
	month, err := queries.LedgerPeriodStatus(ctx, sqlc.LedgerPeriodStatusParams{Companies: companies, ID: ledgerPeriodID})
	switch {
	case err != nil:
		return err
	case !month.Kept:
		return pgx.ErrNoRows
	case month.Status == "LOCKED":
		return ErrPeriodHardClosed
	}
	return nil
}

func isAllowedChecklistStatus(status ChecklistStatus) bool {
	switch status {
	case ChecklistStatusPending, ChecklistStatusInProgress, ChecklistStatusDone, ChecklistStatusSkipped:
		return true
	default:
		return false
	}
}

var defaultChecklist = []ChecklistDefinition{
	{Code: "BANK_RECON", Label: "Bank reconciliation completed"},
	{Code: "AP_SUBLEDGER", Label: "AP subledger reconciled"},
	{Code: "AR_SUBLEDGER", Label: "AR subledger reconciled"},
}

// registerMessages makes the refusals above readable: anything unregistered is
// shown to the user as an unexpected error.
var registerMessages = sync.OnceFunc(func() {
	for err, message := range map[error]string{
		ErrPeriodHardClosed:       "Periode sudah hard close dan tidak dapat diubah.",
		ErrChecklistLocked:        "Checklist tidak dapat diubah pada status ini.",
		ErrRunNotFound:            "Close run tidak ditemukan.",
		ErrPeriodNotFound:         "Periode tidak ditemukan.",
		ErrPeriodOverlap:          "Periode tumpang tindih dengan periode lain.",
		ErrInvalidChecklistStatus: "Status checklist tidak valid.",
		ErrChecklistIncomplete:    "Selesaikan semua checklist sebelum hard close.",
		ErrActiveRunExists:        "Periode ini sudah memiliki close run. Lanjutkan atau batalkan dahulu.",
		ErrOtherCalendar:          "Perusahaan lain memakai tanggal periode yang berbeda untuk hari-hari ini. Pakai tanggal yang sama. / Another company uses other period dates for these days. Use the same dates.",
		ErrPeriodInUse:            "Periode ini sudah dipakai dan tidak dapat dihapus. / This period is in use and cannot be deleted.",
		ErrPeriodTooLong:          "Satu periode paling lama 366 hari. / A period has 366 days at most.",
		ErrPeriodTransition:       "Status periode sudah berubah. Muat ulang halaman.",
		ErrRunNotCancellable:      "Hanya close run yang periodenya masih terbuka yang dapat dibatalkan.",
		ErrReasonRequired:         "Alasan wajib diisi.",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
})
