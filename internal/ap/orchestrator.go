package ap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

// ErrActorMismatch is returned when the actor carried by a processing task
// contradicts the invoice's recorded creator.
var ErrActorMismatch = errors.New("ap: task actor does not match invoice creator")

// ErrInvoiceProcessingBusy is returned when another session holds the
// per-invoice processing lock. It is deliberately retryable (the worker must
// not wrap it with asynq.SkipRetry): returning nil would mark the task
// complete even when the lock belongs to an orphaned session of a crashed
// worker, leaving the invoice DRAFT with no matching run. Once the holder
// finishes (or PostgreSQL terminates an orphaned holder, see
// processingLockIdleTimeout) a retry converges without new effects.
var ErrInvoiceProcessingBusy = errors.New("ap: invoice processing is held by another session")

type Orchestrator struct {
	matchingService  *MatchingService
	exceptionService *ExceptionService
	apService        *Service
	repo             Repository
	logger           *slog.Logger
}

func NewOrchestrator(ms *MatchingService, es *ExceptionService, as *Service, repo Repository) *Orchestrator {
	return &Orchestrator{
		matchingService:  ms,
		exceptionService: es,
		apService:        as,
		repo:             repo,
		logger:           slog.Default(),
	}
}

// ProcessInvoice runs matching for a newly created invoice and either records
// an exception or auto-posts it. It is safe under duplicate and concurrent
// delivery of the ap:invoice_process task:
//
//  1. A non-blocking per-invoice advisory lock serializes processing. A
//     concurrent duplicate returns ErrInvoiceProcessingBusy immediately,
//     without any write, so asynq retries it. It must not return nil: the
//     holder may be an orphaned session of a crashed worker, in which case
//     asynq redelivers the holder's own task and a nil return would complete
//     it with the invoice still unprocessed. The lock transaction carries
//     idle_in_transaction_session_timeout (processingLockIdleTimeout), so an
//     orphan is terminated server-side and a later retry acquires the lock.
//     Everything after the lock is idempotent (steps 2-3), so retries that
//     run after the holder finished are no-ops, and a task whose retries are
//     exhausted while the lock stays busy is archived (visible), never
//     silently completed. The retry budget that outlasts the orphan bound is
//     documented at jobs.APInvoiceProcessMaxRetry.
//  2. Attribution integrity (not authorization): the actor recorded as run_by
//     and posted_by is the invoice's created_by. A payload actor that
//     contradicts a recorded creator returns ErrActorMismatch with no writes,
//     even for an already posted invoice. Legacy invoices with a NULL creator
//     keep the payload actor.
//  3. Only DRAFT invoices are processed. At most one matching run is created
//     per invoice by this path, and an exception is created only if none of
//     the same type exists for the same invoice and run, in any status, so a
//     redelivery after a user resolved an exception creates nothing new.
//
// Re-running matching after a data fix is not done here: there is no re-run
// producer (the task is enqueued only at invoice creation). A future
// "re-run matching" action must call MatchingService.RunMatch directly, which
// always creates a new run row; exceptions for that new run are keyed by the
// new run ID and are therefore not suppressed by this dedupe.
func (o *Orchestrator) ProcessInvoice(ctx context.Context, companyID, invoiceID, createdBy int64) error {
	release, acquired, err := o.repo.AcquireProcessingLock(ctx, invoiceID)
	if err != nil {
		return fmt.Errorf("acquire AP processing lock: %w", err)
	}
	if !acquired {
		o.logger.Info("AP invoice processing lock is busy; task will be retried", slog.Int64("invoice_id", invoiceID))
		return fmt.Errorf("%w: invoice %d", ErrInvoiceProcessingBusy, invoiceID)
	}
	defer release()

	inv, err := o.invoice(ctx, companyID, invoiceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrInvoiceNotFound) {
			return fmt.Errorf("%w: id %d", ErrInvoiceNotFound, invoiceID)
		}
		return fmt.Errorf("load AP invoice: %w", err)
	}

	actor := inv.CreatedBy
	if createdBy != 0 && actor != 0 && createdBy != actor {
		o.logger.Warn("AP invoice processing actor mismatch; rejecting task",
			slog.Int64("invoice_id", invoiceID),
			slog.Int64("payload_actor", createdBy),
			slog.Int64("invoice_created_by", actor))
		return fmt.Errorf("%w: invoice %d", ErrActorMismatch, invoiceID)
	}
	if actor == 0 {
		actor = createdBy
	}

	if inv.Status != APStatusDraft {
		return nil
	}

	run, err := o.repo.GetLatestMatchingRun(ctx, invoiceID)
	if err != nil {
		return fmt.Errorf("load latest matching run: %w", err)
	}
	if run == nil {
		matchRun, err := o.matchingService.RunMatch(ctx, *inv.CompanyID, invoiceID, actor)
		if err != nil {
			if errors.Is(err, ErrMatchingPolicyNotFound) {
				return o.createExceptionOnce(ctx, APException{
					APInvoiceID:   invoiceID,
					ExceptionType: "MISSING_MAPPING",
					Severity:      "HIGH",
					Reason:        "No matching policy found",
				})
			}
			return fmt.Errorf("failed to run match: %w", err)
		}
		run = &matchRun
	}

	return o.evaluateRun(ctx, inv, actor, run)
}

func (o *Orchestrator) evaluateRun(ctx context.Context, inv APInvoice, actor int64, run *MatchingRun) error {
	invoiceID := inv.ID
	runID := run.ID
	switch run.Status {
	case MatchException:
		return o.exceptionService.differs(ctx, *run)
	case matchDuplicate:
		return o.createExceptionOnce(ctx, APException{
			APInvoiceID:     invoiceID,
			APMatchingRunID: &runID,
			ExceptionType:   "DUPLICATE",
			Severity:        "HIGH",
			Reason:          "Duplicate candidate",
		})
	case MatchExact, MatchTolerated:
		if run.ActionRecommended != "AUTO_POST" {
			return nil // somebody with finance.ap.post looks at it
		}
		postErr := o.apService.PostAPInvoice(ctx, PostAPInvoiceInput{
			CompanyID: *inv.CompanyID,
			InvoiceID: invoiceID,
			PostedBy:  actor,
			Automatic: true,
		})
		if postErr == nil || errors.Is(postErr, ErrNotAutomatic) || errors.Is(postErr, ErrMatchingOutdated) || errors.Is(postErr, ErrDifferencesOpen) {
			return nil // somebody has changed the draft in the meantime, and goes on with it
		}
		if excErr := o.createExceptionOnce(ctx, APException{
			APInvoiceID:     invoiceID,
			APMatchingRunID: &runID,
			ExceptionType:   "CLOSED_PERIOD", // Default guess, could be parsed from err
			Severity:        "HIGH",
			Reason:          fmt.Sprintf("Failed to post: %v", postErr),
		}); excErr != nil {
			return fmt.Errorf("failed to post invoice: %v (and %w)", postErr, excErr)
		}
		return nil
	}
	return nil
}

// invoice loads the invoice of a task. A task that an earlier release has queued names no
// company, and finds it first. An invoice without a company is not found, as on every page.
func (o *Orchestrator) invoice(ctx context.Context, companyID, invoiceID int64) (APInvoice, error) {
	if companyID == 0 {
		var err error
		if companyID, err = o.repo.CompanyOfAPInvoice(ctx, invoiceID); err != nil {
			return APInvoice{}, err
		}
	}
	return o.repo.GetAPInvoice(ctx, companyID, invoiceID)
}

// createExceptionOnce creates exc unless an exception of the same type already
// exists for the same invoice and matching run, regardless of its status.
func (o *Orchestrator) createExceptionOnce(ctx context.Context, exc APException) error {
	exists, err := o.repo.ExceptionExists(ctx, exc.APInvoiceID, exc.APMatchingRunID, exc.ExceptionType)
	if err != nil {
		return fmt.Errorf("check existing AP exception: %w", err)
	}
	if exists {
		return nil
	}
	if _, err := o.exceptionService.CreateException(ctx, exc); err != nil {
		return fmt.Errorf("failed to create exception: %w", err)
	}
	return nil
}
