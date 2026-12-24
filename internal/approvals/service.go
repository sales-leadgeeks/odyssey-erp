package approvals

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

var (
	ErrNoPolicy    = errors.New("approvals: no matching policy")
	ErrNotAssigned = errors.New("approvals: user is not assigned to current step")
	ErrInvalid     = errors.New("approvals: invalid input")
	// ErrAlreadyDecided means the request is no longer PENDING (approved,
	// rejected or cancelled), e.g. a double click or a second approver acting
	// late. It wraps ErrInvalid so existing errors.Is(err, ErrInvalid) checks
	// still match.
	ErrAlreadyDecided = fmt.Errorf("%w: request already decided", ErrInvalid)
)

type Store interface {
	ResolvePolicy(context.Context, string, *int64, float64) (Policy, error)
	CreateRequest(context.Context, Policy, Submission) (Request, []int64, error)
	Decide(context.Context, int64, int64, string, string) (DecisionResult, error)
	ListInbox(context.Context, int64) ([]Assignment, error)
	ListPolicies(ctx context.Context, companyID int64) ([]Policy, error)
	CreatePolicy(context.Context, CreatePolicyInput) (Policy, error)
	EscalateOverdue(context.Context) ([]Assignment, error)
	CreateDelegation(context.Context, DelegationInput) error
	FindPendingRequest(context.Context, string, int64) (Request, error)
	FindDecidedRequest(context.Context, string, int64) (Request, error)
}

type Notifier interface {
	Assigned(context.Context, int64, Request) error
	Escalated(context.Context, int64, Request) error
	Completed(context.Context, int64, Request, string) error
}
type Finalizer interface {
	FinalizeApproval(context.Context, Request, string, int64, string) error
}

type Service struct {
	store      Store
	notifier   Notifier
	finalizers map[string]Finalizer
}

func NewService(store Store, notifier Notifier) *Service {
	return &Service{store: store, notifier: notifier, finalizers: map[string]Finalizer{}}
}
func (s *Service) RegisterFinalizer(module string, f Finalizer) {
	if f != nil {
		s.finalizers[strings.ToUpper(strings.TrimSpace(module))] = f
	}
}

func (s *Service) Submit(ctx context.Context, in Submission) (Request, error) {
	in.Module = strings.ToUpper(strings.TrimSpace(in.Module))
	if in.Module == "" || in.DocumentID <= 0 || in.RequesterID <= 0 || in.Amount < 0 {
		return Request{}, ErrInvalid
	}
	policy, err := s.store.ResolvePolicy(ctx, in.Module, in.CompanyID, in.Amount)
	if err != nil {
		return Request{}, err
	}
	request, assignees, err := s.store.CreateRequest(ctx, policy, in)
	if err != nil {
		return Request{}, err
	}
	for _, userID := range assignees {
		if s.notifier != nil {
			_ = s.notifier.Assigned(ctx, userID, request)
		}
	}
	return request, nil
}

// FinalizeError reports that the decision was committed but the module
// finalizer failed afterwards. Error() and Unwrap() expose the finalizer's
// error unchanged, so existing errors.Is checks and messages still work.
type FinalizeError struct{ Err error }

func (e *FinalizeError) Error() string { return e.Err.Error() }
func (e *FinalizeError) Unwrap() error { return e.Err }

func (s *Service) Decide(ctx context.Context, requestID, actorID int64, decision, note string) (DecisionResult, error) {
	decision = strings.ToUpper(strings.TrimSpace(decision))
	if requestID <= 0 || actorID <= 0 || (decision != DecisionApprove && decision != DecisionReject) {
		return DecisionResult{}, ErrInvalid
	}
	result, err := s.store.Decide(ctx, requestID, actorID, decision, strings.TrimSpace(note))
	if err != nil {
		return DecisionResult{}, err
	}
	for _, userID := range result.AssignedTo {
		if s.notifier != nil {
			_ = s.notifier.Assigned(ctx, userID, result.Request)
		}
	}
	if result.Finalized {
		if f := s.finalizers[result.Request.Module]; f != nil {
			if err := f.FinalizeApproval(ctx, result.Request, result.Request.Status, actorID, note); err != nil {
				return DecisionResult{}, &FinalizeError{Err: err}
			}
		}
		if s.notifier != nil {
			_ = s.notifier.Completed(ctx, result.Request.RequesterID, result.Request, result.Request.Status)
		}
	}
	return result, nil
}
func (s *Service) DecideDocument(ctx context.Context, module string, documentID, actorID int64, decision, note string) (DecisionResult, error) {
	module = strings.ToUpper(strings.TrimSpace(module))
	req, err := s.store.FindPendingRequest(ctx, module, documentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.applyAgain(ctx, module, documentID, actorID, decision, note)
	}
	if err != nil {
		return DecisionResult{}, err
	}
	return s.Decide(ctx, req.ID, actorID, decision, note)
}

// applyAgain finishes a decision that was taken but not applied to its document
// (see FinalizeError): repeating the same decision applies it. The finalizer
// refuses a document that has moved on.
func (s *Service) applyAgain(ctx context.Context, module string, documentID, actorID int64, decision, note string) (DecisionResult, error) {
	status := map[string]string{DecisionApprove: StatusApproved, DecisionReject: StatusRejected}[strings.ToUpper(strings.TrimSpace(decision))]
	req, err := s.store.FindDecidedRequest(ctx, module, documentID)
	if err != nil {
		return DecisionResult{}, err
	}
	finalizer := s.finalizers[module]
	if finalizer == nil || req.Status != status {
		return DecisionResult{}, ErrInvalid
	}
	if err := finalizer.FinalizeApproval(ctx, req, req.Status, actorID, note); err != nil {
		return DecisionResult{}, &FinalizeError{Err: err}
	}
	return DecisionResult{Request: req, Finalized: true}, nil
}

func (s *Service) Inbox(ctx context.Context, userID int64) ([]Assignment, error) {
	if userID <= 0 {
		return nil, ErrInvalid
	}
	return s.store.ListInbox(ctx, userID)
}
func (s *Service) Policies(ctx context.Context, companyID int64) ([]Policy, error) {
	return s.store.ListPolicies(ctx, companyID)
}
func (s *Service) CreatePolicy(ctx context.Context, in CreatePolicyInput) (Policy, error) {
	in.Name, in.Module = strings.TrimSpace(in.Name), strings.ToUpper(strings.TrimSpace(in.Module))
	if in.Name == "" || in.Module == "" || in.CreatedBy <= 0 || len(in.Steps) == 0 || in.MinAmount < 0 {
		return Policy{}, ErrInvalid
	}
	if in.CompanyID == nil || *in.CompanyID <= 0 {
		return Policy{}, ErrInvalid // one without a company would govern all of them
	}
	return s.store.CreatePolicy(ctx, in)
}
func (s *Service) Escalate(ctx context.Context) (int, error) {
	items, err := s.store.EscalateOverdue(ctx)
	if err != nil {
		return 0, err
	}
	for _, item := range items {
		if s.notifier != nil {
			_ = s.notifier.Escalated(ctx, item.ApproverID, Request{ID: item.RequestID, Module: item.Module, DocumentID: item.DocumentID, Status: StatusPending})
		}
	}
	return len(items), nil
}
func (s *Service) Delegate(ctx context.Context, in DelegationInput) error {
	if in.DelegatorID <= 0 || in.DelegateID <= 0 || in.DelegatorID == in.DelegateID || !in.EndsAt.After(in.StartsAt) {
		return ErrInvalid
	}
	in.Module = strings.ToUpper(strings.TrimSpace(in.Module))
	return s.store.CreateDelegation(ctx, in)
}
