package approvals

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrNoPolicy    = errors.New("approvals: no matching policy")
	ErrNotAssigned = errors.New("approvals: user is not assigned to current step")
	ErrInvalid     = errors.New("approvals: invalid input")
	// ErrNoApprovers means that a step has fewer people than approvals.
	ErrNoApprovers = errors.New("approvals: not enough approvers")
	// ErrOwnRequest means that the requester tried to approve.
	ErrOwnRequest = errors.New("approvals: requester cannot approve")
	// ErrNotStuck means that somebody can still decide a request.
	ErrNotStuck = errors.New("approvals: somebody can decide the request")
	// ErrStandIn means that whoever was named cannot decide the request.
	ErrStandIn = errors.New("approvals: this person cannot stand in")
	// ErrOwnStandIn means that a requester tried to name who decides their request.
	ErrOwnStandIn = errors.New("approvals: requester cannot name a stand-in")
	// ErrAlreadyDecided means the request is no longer PENDING (approved,
	// rejected or cancelled), e.g. a double click or a second approver acting
	// late.
	ErrAlreadyDecided = errors.New("approvals: request already decided")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalid:        "Periksa kembali isian: ada nilai atau pilihan yang kurang atau tidak dapat dipakai / Check the form: a value or choice is missing or cannot be used",
		ErrNoPolicy:       "Belum ada kebijakan persetujuan yang berlaku untuk dokumen ini / No approval policy applies to this document yet",
		ErrNoApprovers:    "Tidak cukup penyetuju untuk kebijakan ini: mereka harus aktif dan bekerja di perusahaan ini dan dapat membuka persetujuan, dan pemohon tidak dihitung kecuali kebijakan mengizinkannya / This policy has not enough approvers: they have to be active, work in this company and be able to open approvals, and the requester does not count unless the policy allows it",
		ErrNotStuck:       "Masih ada yang dapat memutuskan permintaan ini / Somebody can still decide this request",
		ErrStandIn:        "Pilih orang lain: bukan Anda sendiri atau pemohon, dan ia boleh menyetujui di perusahaan ini / Choose somebody else: not yourself or the requester, and somebody who may approve in this company",
		ErrOwnStandIn:     "Ini permintaan Anda sendiri; orang lain harus menunjuk siapa yang memutuskannya / This is your own request; somebody else has to name who decides it",
		ErrOwnRequest:     "Permintaan sendiri tidak dapat disetujui sendiri / You cannot approve your own request",
		ErrNotAssigned:    "Permintaan ini tidak ditugaskan kepada Anda / This request is not assigned to you",
		ErrAlreadyDecided: "Permintaan ini sudah diputuskan / This request has already been decided",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Store keeps policies, requests and decisions.
type Store interface {
	// Submit uses the transaction of the caller, or its own when tx is nil.
	Submit(ctx context.Context, tx pgx.Tx, in Submission) (Request, []int64, error)
	Decide(context.Context, int64, int64, string, string) (DecisionResult, error)
	ListInbox(context.Context, int64) ([]Assignment, error)
	ListPolicies(ctx context.Context, companyID int64) ([]Policy, error)
	CreatePolicy(context.Context, CreatePolicyInput) (Policy, error)
	// Staff lists the active users who may work in the company.
	Staff(ctx context.Context, companyID int64) ([]Person, error)
	SetPolicy(ctx context.Context, companyID int64, everyCompany bool, change PolicyChange) error
	Refresh(ctx context.Context) ([]Assignment, error)
	// Stuck lists the requests of a company that nobody can decide.
	Stuck(ctx context.Context, companyID int64) ([]Request, error)
	// NameStandIn lets userID decide the current step of such a request, and returns whom to tell.
	NameStandIn(ctx context.Context, companyID, requestID, userID, actorID int64, reason string) ([]Assignment, error)
	EscalateOverdue(context.Context) ([]Assignment, error)
	CreateDelegation(context.Context, DelegationInput) error
	// Delegations lists what somebody has delegated and has not ended.
	Delegations(ctx context.Context, delegatorID int64) ([]Delegation, error)
	EndDelegation(ctx context.Context, delegatorID, companyID, id int64) error
	// FindPendingRequest finds what was asked about a document that the caller has found in the company. A request of an
	// earlier release may name no company.
	FindPendingRequest(ctx context.Context, companyID int64, module string, documentID int64) (Request, error)
	// FindDecidedRequest returns the last request of a document when it has been decided, with its last decision.
	FindDecidedRequest(ctx context.Context, companyID int64, module string, documentID int64) (Request, error)
	// OwnDecision does the same for a request that actorID has decided, in whichever company.
	OwnDecision(ctx context.Context, actorID, requestID int64) (Request, error)
	MarkApplied(ctx context.Context, request Request) error
}

type Notifier interface {
	Assigned(context.Context, int64, Request) error
	Escalated(context.Context, int64, Request) error
	Completed(context.Context, int64, Request, string) error
}

// Finalizer applies a decision to its document. It may be called again for the
// same request, and then has nothing left to do.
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

// Submit asks for the approval of a document.
func (s *Service) Submit(ctx context.Context, in Submission) (Request, error) {
	request, notify, err := s.submit(ctx, nil, in)
	if err != nil {
		return Request{}, err
	}
	notify(ctx)
	return request, nil
}

// SubmitTx is Submit on the transaction in which the caller has locked the
// document and moved it on. The caller calls notify after the commit.
func (s *Service) SubmitTx(ctx context.Context, tx pgx.Tx, in Submission) (request Request, notify func(context.Context), err error) {
	if tx == nil {
		return Request{}, nil, ErrInvalid
	}
	return s.submit(ctx, tx, in)
}

func (s *Service) submit(ctx context.Context, tx pgx.Tx, in Submission) (Request, func(context.Context), error) {
	in.Module = strings.ToUpper(strings.TrimSpace(in.Module))
	if in.Module == "" || in.DocumentID <= 0 || in.RequesterID <= 0 || in.Amount < 0 {
		return Request{}, nil, ErrInvalid
	}
	request, assignees, err := s.store.Submit(ctx, tx, in)
	if err != nil {
		return Request{}, nil, err
	}
	return request, func(ctx context.Context) {
		for _, userID := range assignees {
			if s.notifier != nil {
				_ = s.notifier.Assigned(ctx, userID, request)
			}
		}
	}, nil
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
	if errors.Is(err, ErrAlreadyDecided) {
		// The person who decided repeats a decision that did not arrive.
		if req, findErr := s.store.OwnDecision(ctx, actorID, requestID); findErr == nil && !req.Applied && req.Status == decided(decision) {
			return s.apply(ctx, req)
		}
	}
	if err != nil {
		return DecisionResult{}, err
	}
	for _, userID := range result.AssignedTo {
		if s.notifier != nil {
			_ = s.notifier.Assigned(ctx, userID, result.Request)
		}
	}
	if result.Finalized {
		request := result.Request
		request.DecidedBy, request.Note = actorID, strings.TrimSpace(note)
		if _, err := s.apply(ctx, request); err != nil {
			return DecisionResult{}, err
		}
	}
	return result, nil
}

// decided is the status a request has after a decision.
func decided(decision string) string {
	return map[string]string{DecisionApprove: StatusApproved, DecisionReject: StatusRejected}[strings.ToUpper(strings.TrimSpace(decision))]
}

// apply hands a decision to its document, in the name of the person who took it.
func (s *Service) apply(ctx context.Context, req Request) (DecisionResult, error) {
	if finalizer := s.finalizers[req.Module]; finalizer != nil {
		if req.CompanyID != nil { // the approver may work in another one
			ctx = shared.WithAuditCompany(ctx, *req.CompanyID)
		}
		if err := finalizer.FinalizeApproval(ctx, req, req.Status, req.DecidedBy, req.Note); err != nil {
			return DecisionResult{}, &FinalizeError{Err: err}
		}
	}
	if err := s.store.MarkApplied(ctx, req); err != nil {
		// It has arrived; repeating it finds nothing left to do.
		slog.ErrorContext(ctx, "mark approval as applied", slog.Int64("request_id", req.ID), slog.Any("error", err))
	}
	if s.notifier != nil {
		_ = s.notifier.Completed(ctx, req.RequesterID, req, req.Status)
	}
	return DecisionResult{Request: req, Finalized: true}, nil
}

// DecideDocument decides the request about a document that the caller has found in the company.
func (s *Service) DecideDocument(ctx context.Context, companyID int64, module string, documentID, actorID int64, decision, note string) (DecisionResult, error) {
	module = strings.ToUpper(strings.TrimSpace(module))
	req, err := s.store.FindPendingRequest(ctx, companyID, module, documentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.applyAgain(ctx, companyID, module, documentID, decision)
	}
	if err != nil {
		return DecisionResult{}, err
	}
	return s.Decide(ctx, req.ID, actorID, decision, note)
}

// applyAgain finishes a decision that was taken but not applied to its document
// (see FinalizeError): repeating the same decision applies it. The finalizer
// refuses a document that has moved on.
func (s *Service) applyAgain(ctx context.Context, companyID int64, module string, documentID int64, decision string) (DecisionResult, error) {
	req, err := s.store.FindDecidedRequest(ctx, companyID, module, documentID)
	if err != nil {
		return DecisionResult{}, err
	}
	if s.finalizers[module] == nil || req.Applied || req.Status != decided(decision) {
		return DecisionResult{}, ErrInvalid
	}
	return s.apply(ctx, req)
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
	if in.MaxAmount != nil && *in.MaxAmount < in.MinAmount {
		return Policy{}, ErrInvalid
	}
	for _, step := range in.Steps {
		chosen := 0
		for _, set := range []bool{step.ApproverUserID != nil, step.ApproverRoleID != nil, step.ApproverManager} {
			if set {
				chosen++
			}
		}
		if chosen != 1 || step.RequiredApprovals < 0 || (step.RequiredApprovals > 1 && step.ApproverRoleID == nil) {
			return Policy{}, ErrInvalid // more than one approval takes a role
		}
	}
	return s.store.CreatePolicy(ctx, in)
}

// SetPolicy switches a policy, or whether it lets the requester approve. Requests
// that were made under one that is switched off go on.
func (s *Service) SetPolicy(ctx context.Context, companyID int64, everyCompany bool, change PolicyChange) error {
	if change.PolicyID <= 0 || companyID <= 0 {
		return ErrInvalid
	}
	return s.store.SetPolicy(ctx, companyID, everyCompany, change)
}

// Staff lists the active users who may work in the company.
func (s *Service) Staff(ctx context.Context, companyID int64) ([]Person, error) {
	return s.store.Staff(ctx, companyID)
}

// Modules lists what can be approved.
func (s *Service) Modules() []string { return slices.Sorted(maps.Keys(s.finalizers)) }

// Escalate asks whoever has become responsible for a pending step, and reminds the
// approvers of overdue ones, once a day each.
func (s *Service) Escalate(ctx context.Context) (int, error) {
	added, err := s.store.Refresh(ctx)
	if err != nil {
		return 0, err
	}
	for _, a := range added {
		if s.notifier != nil {
			_ = s.notifier.Assigned(ctx, a.ApproverID, Request{ID: a.RequestID, Module: a.Module, DocumentID: a.DocumentID, CurrentStep: a.StepOrder, Status: StatusPending, AskedAgain: time.Now()})
		}
	}
	items, err := s.store.EscalateOverdue(ctx)
	if err != nil {
		return 0, err
	}
	for _, item := range items {
		if s.notifier != nil {
			_ = s.notifier.Escalated(ctx, item.ApproverID, Request{ID: item.RequestID, Module: item.Module, DocumentID: item.DocumentID, CurrentStep: item.StepOrder, Status: StatusPending})
		}
	}
	return len(items), nil
}

// Stuck lists the requests of a company that nobody can decide, such as after the only approver of a step has left.
func (s *Service) Stuck(ctx context.Context, companyID int64) ([]Request, error) {
	return s.store.Stuck(ctx, companyID)
}

// NameStandIn lets somebody decide the current step of such a request, and tells them. Whoever names them is somebody
// else, and says why.
func (s *Service) NameStandIn(ctx context.Context, companyID, requestID, userID, actorID int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if userID <= 0 || userID == actorID {
		return ErrStandIn
	}
	if reason == "" || len(reason) > 500 {
		return shared.NewValidationError("", "Tulis alasannya / Say why")
	}
	asked, err := s.store.NameStandIn(ctx, companyID, requestID, userID, actorID, reason)
	if err != nil {
		return err
	}
	for _, a := range asked {
		if s.notifier != nil {
			_ = s.notifier.Assigned(ctx, a.ApproverID, Request{ID: a.RequestID, Module: a.Module, DocumentID: a.DocumentID, CurrentStep: a.StepOrder, Status: StatusPending, AskedAgain: time.Now()})
		}
	}
	return nil
}

// Delegations lists what somebody has delegated and has not ended.
func (s *Service) Delegations(ctx context.Context, delegatorID int64) ([]Delegation, error) {
	return s.store.Delegations(ctx, delegatorID)
}

// EndDelegation ends a delegation of the delegator now.
func (s *Service) EndDelegation(ctx context.Context, delegatorID, companyID, id int64) error {
	return s.store.EndDelegation(ctx, delegatorID, companyID, id)
}

func (s *Service) Delegate(ctx context.Context, in DelegationInput) error {
	if in.DelegatorID <= 0 || in.DelegateID <= 0 || in.DelegatorID == in.DelegateID || !in.EndsAt.After(in.StartsAt) {
		return ErrInvalid
	}
	in.Module = strings.ToUpper(strings.TrimSpace(in.Module))
	return s.store.CreateDelegation(ctx, in)
}
