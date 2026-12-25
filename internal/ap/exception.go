package ap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

var ErrInvalidExceptionResolution = errors.New("exception resolution must be RESOLVED or REJECTED")
var ErrExceptionCompanyScopeRequired = errors.New("company scope is required")
var ErrExceptionAlreadyClosed = errors.New("exception is already closed")
var ErrExceptionResolverRequired = errors.New("exception resolver is required")

type ExceptionService struct {
	repo Repository
}

func NewExceptionService(repo Repository) *ExceptionService {
	return &ExceptionService{repo: repo}
}

func (s *ExceptionService) CreateException(ctx context.Context, exc APException) (int64, error) {
	if exc.Status == "" {
		exc.Status = "OPEN"
	}
	if exc.SLADueAt == nil {
		sla := time.Now().Add(24 * time.Hour)
		exc.SLADueAt = &sla
	}
	var id int64
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		id, err = tx.CreateAPException(ctx, exc)
		return err
	})
	return id, err
}

// differs asks somebody to decide about the differences that a run found.
func (s *ExceptionService) differs(ctx context.Context, run MatchingRun) error {
	exists, err := s.repo.ExceptionExists(ctx, run.APInvoiceID, &run.ID, "MISMATCH")
	if err != nil || exists {
		return err
	}
	var reasons []string
	for _, reason := range run.Reasons {
		reasons = append(reasons, ReasonLabel(reason))
	}
	for _, line := range run.Lines {
		for _, reason := range line.Reasons {
			if label := ReasonLabel(reason); !slices.Contains(reasons, label) {
				reasons = append(reasons, label)
			}
		}
	}
	_, err = s.CreateException(ctx, APException{APInvoiceID: run.APInvoiceID, APMatchingRunID: &run.ID, ExceptionType: "MISMATCH", Severity: "HIGH", Reason: "Matching failed: " + strings.Join(reasons, "; ")})
	return err
}

func (s *ExceptionService) ListExceptions(ctx context.Context, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	if limit == 0 {
		limit = 100
	}
	return s.repo.ListAPExceptions(ctx, status, ownerID, invoiceID, limit, offset)
}

// ListExceptionsForCompany applies the tenant boundary in the repository
// query before pagination and workbench filters are evaluated.
func (s *ExceptionService) ListExceptionsForCompany(ctx context.Context, companyID int64, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	if companyID <= 0 {
		return nil, ErrExceptionCompanyScopeRequired
	}
	if limit == 0 {
		limit = 100
	}
	return s.repo.ListAPExceptionsForCompany(ctx, companyID, status, ownerID, invoiceID, limit, offset)
}

// GetException returns one exception for request-level scope checks and
// detail views. Keeping this wrapper on the service prevents handlers from
// reaching through to the repository directly.
func (s *ExceptionService) GetException(ctx context.Context, id int64) (APException, error) {
	return s.repo.GetAPException(ctx, id)
}

// GetExceptionForCompany keeps single-record reads inside the same SQL scope
// as list and update operations. A cross-company ID is therefore indistinguishable
// from a missing exception to callers.
func (s *ExceptionService) GetExceptionForCompany(ctx context.Context, companyID, id int64) (APException, error) {
	if companyID <= 0 {
		return APException{}, ErrExceptionCompanyScopeRequired
	}
	return s.repo.GetAPExceptionForCompany(ctx, companyID, id)
}

// ResolveExceptionWithComment decides about an exception, with the reason, which cannot be
// changed afterwards.
func (s *ExceptionService) ResolveExceptionWithComment(ctx context.Context, id int64, resolvedBy int64, resolution, comment string) error {
	return s.resolveException(ctx, 0, id, resolvedBy, resolution, comment)
}

func (s *ExceptionService) resolveException(ctx context.Context, companyID, id, resolvedBy int64, resolution, comment string) error {
	if resolvedBy <= 0 {
		return ErrExceptionResolverRequired
	}
	resolution = strings.ToUpper(strings.TrimSpace(resolution))
	if resolution != "RESOLVED" && resolution != "REJECTED" {
		return ErrInvalidExceptionResolution
	}
	comment = strings.TrimSpace(comment)
	var exc APException
	var err error
	if companyID > 0 {
		exc, err = s.repo.GetAPExceptionForCompany(ctx, companyID, id)
	} else {
		exc, err = s.repo.GetAPException(ctx, id)
	}
	if err != nil {
		return err
	}
	if exc.Status == "RESOLVED" || exc.Status == "REJECTED" {
		return ErrExceptionAlreadyClosed
	}
	if comment == "" {
		return ErrExceptionReason
	}
	if resolution == "RESOLVED" {
		// Accepting a difference pays more than was agreed. Neither who made the invoice
		// decides that, nor who entered what it bills now.
		invoice, err := s.repo.GetAPInvoice(ctx, exc.APInvoiceID)
		if err != nil {
			return err
		}
		run, err := s.repo.GetLatestMatchingRun(ctx, exc.APInvoiceID)
		if err != nil {
			return err
		}
		if invoice.CreatedBy == resolvedBy || run != nil && run.RunBy != nil && *run.RunBy == resolvedBy {
			return ErrOwnException
		}
	}

	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if companyID > 0 {
			return tx.ResolveAPExceptionForCompany(ctx, companyID, id, resolution, resolvedBy, comment)
		}
		return tx.ResolveAPException(ctx, id, resolution, resolvedBy, comment)
	})
}

// ResolveExceptionForCompanyWithComment performs a tenant-scoped terminal
// transition and appends its comment in the same database transaction.
func (s *ExceptionService) ResolveExceptionForCompanyWithComment(ctx context.Context, companyID, id, resolvedBy int64, resolution, comment string) error {
	if companyID <= 0 {
		return ErrExceptionCompanyScopeRequired
	}
	return s.resolveException(ctx, companyID, id, resolvedBy, resolution, comment)
}

// ListResolutionEventsForCompany returns append-only terminal-resolution
// evidence under the same tenant key used by the workbench.
func (s *ExceptionService) ListResolutionEventsForCompany(ctx context.Context, companyID, exceptionID int64) ([]APExceptionResolutionEvent, error) {
	if companyID <= 0 {
		return nil, ErrExceptionCompanyScopeRequired
	}
	return s.repo.ListAPExceptionResolutionEventsForCompany(ctx, companyID, exceptionID)
}
