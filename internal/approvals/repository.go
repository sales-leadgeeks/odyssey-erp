package approvals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// dbPool is the subset of *pgxpool.Pool the repository uses; tests substitute pgxmock.
type dbPool interface {
	Begin(context.Context) (pgx.Tx, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type Repository struct {
	pool           dbPool
	globalRoles    []string
	rolesInCompany bool
}

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// SetAccess tells the engine how this installation grants roles: who works in
// every company, and whether a role is held in one company or in all.
func (r *Repository) SetAccess(globalRoles []string, rolesInCompany bool) {
	for _, role := range globalRoles {
		r.globalRoles = append(r.globalRoles, strings.ToLower(strings.TrimSpace(role)))
	}
	r.rolesInCompany = rolesInCompany
}

// staffSQL lists the active users who may work in company $1 ($2: roles that work
// in every company). A request without a company takes any active user.
const staffSQL = `SELECT u.id FROM users u WHERE u.is_active AND ($1::bigint IS NULL
	OR EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))
	OR EXISTS (SELECT 1 FROM user_roles g JOIN roles r ON r.id=g.role_id WHERE g.user_id=u.id AND LOWER(r.name)=ANY(COALESCE($2::text[],'{}'))))`

// approversSQL turns a step into people: the named user ($3) or the holders of
// the role ($4), each replaced by a delegate, and each person once. The requester
// ($5) is left out before that, so that nobody chooses who approves for them.
const approversSQL = `WITH staff AS (SELECT id FROM (` + staffSQL + `) s WHERE id<>$5 OR $6)
SELECT DISTINCT ON (approver) approver, delegator FROM (
	SELECT COALESCE(d.delegate_id,s.id) AS approver, CASE WHEN d.delegate_id IS NOT NULL THEN s.id END AS delegator
	FROM staff s
	LEFT JOIN LATERAL (SELECT d.delegate_id FROM approval_delegations d
		WHERE d.delegator_id=s.id AND d.is_active AND d.starts_at<=NOW() AND d.ends_at>=NOW() AND (d.module IS NULL OR d.module=$7)
		  AND d.delegate_id IN (SELECT id FROM staff) ORDER BY d.starts_at DESC,d.id DESC LIMIT 1) d ON TRUE
	WHERE s.id=$3::bigint
	   OR ($8 AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=s.id AND a.role_id=$4::bigint AND ($1::bigint IS NULL OR a.company_id=$1) AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())))
	   OR (NOT $8 AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id=s.id AND ur.role_id=$4::bigint))
) c ORDER BY approver, delegator NULLS FIRST`

const policyColumns = `id,name,module,company_id,min_amount,max_amount,is_active,allow_requester`

func scanPolicy(row pgx.Row) (Policy, error) {
	var p Policy
	err := row.Scan(&p.ID, &p.Name, &p.Module, &p.CompanyID, &p.MinAmount, &p.MaxAmount, &p.Active, &p.AllowRequester)
	return p, err
}

func (r *Repository) resolvePolicy(ctx context.Context, tx pgx.Tx, module string, companyID *int64, amount float64) (Policy, error) {
	p, err := scanPolicy(tx.QueryRow(ctx, `SELECT `+policyColumns+`
		FROM approval_policies WHERE module=$1 AND is_active=TRUE
		AND (company_id=$2 OR company_id IS NULL) AND min_amount <= $3 AND (max_amount IS NULL OR max_amount >= $3)
		ORDER BY (company_id IS NOT NULL) DESC, min_amount DESC, id DESC LIMIT 1`, module, companyID, amount))
	if errors.Is(err, pgx.ErrNoRows) {
		return Policy{}, ErrNoPolicy
	}
	if err != nil {
		return Policy{}, err
	}
	p.Steps, err = r.loadSteps(ctx, tx, p.ID)
	return p, err
}

type queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (r *Repository) loadSteps(ctx context.Context, q queryer, policyID int64) ([]PolicyStep, error) {
	rows, err := q.Query(ctx, `SELECT id,policy_id,step_order,name,approver_user_id,approver_role_id,approver_manager,required_approvals,escalation_hours
		FROM approval_policy_steps WHERE policy_id=$1 ORDER BY step_order`, policyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var steps []PolicyStep
	for rows.Next() {
		var s PolicyStep
		if err := rows.Scan(&s.ID, &s.PolicyID, &s.Order, &s.Name, &s.ApproverUserID, &s.ApproverRoleID, &s.ApproverManager, &s.RequiredApprovals, &s.EscalationHours); err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// Submit asks for the approval of a document. On the transaction of a caller that
// has locked the document, a request left behind by an earlier attempt is replaced.
func (r *Repository) Submit(ctx context.Context, tx pgx.Tx, in Submission) (Request, []int64, error) {
	if tx != nil {
		if _, err := tx.Exec(ctx, `WITH stale AS (UPDATE approval_requests SET status='CANCELLED',completed_at=NOW(),updated_at=NOW() WHERE module=$1 AND document_id=$2 AND status='PENDING' RETURNING id)
			UPDATE approval_assignments SET status='CANCELLED',updated_at=NOW() WHERE status='PENDING' AND request_id IN (SELECT id FROM stale)`, in.Module, in.DocumentID); err != nil {
			return Request{}, nil, err
		}
		return r.submit(ctx, tx, in)
	}
	var req Request
	var assignees []int64
	err := pgx.BeginFunc(ctx, r.pool, func(own pgx.Tx) error {
		var err error
		req, assignees, err = r.submit(ctx, own, in)
		return err
	})
	if err != nil {
		return Request{}, nil, err
	}
	return req, assignees, nil
}

func (r *Repository) submit(ctx context.Context, tx pgx.Tx, in Submission) (Request, []int64, error) {
	policy, err := r.resolvePolicy(ctx, tx, in.Module, in.CompanyID, in.Amount)
	if err != nil {
		return Request{}, nil, err
	}
	if len(policy.Steps) == 0 {
		return Request{}, nil, ErrNoApprovers
	}
	var req Request
	err = tx.QueryRow(ctx, `INSERT INTO approval_requests(policy_id,module,document_id,company_id,amount,requester_id,current_step,status)
		VALUES($1,$2,$3,$4,$5,$6,$7,'PENDING') RETURNING id,policy_id,module,document_id,company_id,amount,requester_id,current_step,status,submitted_at`,
		policy.ID, in.Module, in.DocumentID, in.CompanyID, in.Amount, in.RequesterID, policy.Steps[0].Order).Scan(&req.ID, &req.PolicyID, &req.Module, &req.DocumentID, &req.CompanyID, &req.Amount, &req.RequesterID, &req.CurrentStep, &req.Status, &req.SubmittedAt)
	if err != nil {
		return Request{}, nil, err
	}
	var first []int64
	for i, step := range policy.Steps {
		people, err := r.approvers(ctx, tx, policy, step, in)
		if err != nil {
			return Request{}, nil, err
		}
		// A step that can never collect its approvals would hold the document
		// forever.
		if len(people) < max(step.RequiredApprovals, 1) {
			return Request{}, nil, fmt.Errorf("%w: step %d has %d of %d", ErrNoApprovers, step.Order, len(people), step.RequiredApprovals)
		}
		for _, p := range people {
			// The time of a step starts when it is reached; see startStep.
			if _, err = tx.Exec(ctx, `INSERT INTO approval_assignments(request_id,policy_step_id,step_order,approver_id,delegated_from,status,due_at)
				VALUES($1,$2,$3,$4,$5,'PENDING',CASE WHEN $6 THEN NOW()+$7::int*INTERVAL '1 hour' END)`, req.ID, step.ID, step.Order, p.userID, p.delegatedFrom, i == 0, step.EscalationHours); err != nil {
				return Request{}, nil, err
			}
			if i == 0 {
				first = append(first, p.userID)
			}
		}
	}
	return req, first, nil
}

type resolvedUser struct {
	userID        int64
	delegatedFrom *int64
}

func (r *Repository) approvers(ctx context.Context, tx pgx.Tx, policy Policy, step PolicyStep, in Submission) ([]resolvedUser, error) {
	user := step.ApproverUserID
	if step.ApproverManager {
		user = &in.ManagerID
	}
	rows, err := tx.Query(ctx, approversSQL, in.CompanyID, r.globalRoles, user, step.ApproverRoleID, in.RequesterID, policy.AllowRequester, in.Module, r.rolesInCompany)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (resolvedUser, error) {
		var u resolvedUser
		err := row.Scan(&u.userID, &u.delegatedFrom)
		return u, err
	})
}

func (r *Repository) assigneesForStep(ctx context.Context, requestID int64, step int) []int64 {
	rows, err := r.pool.Query(ctx, `SELECT approver_id FROM approval_assignments WHERE request_id=$1 AND step_order=$2 AND status='PENDING'`, requestID, step)
	if err != nil {
		return nil
	}
	ids, _ := pgx.CollectRows(rows, pgx.RowTo[int64])
	return ids
}

func (r *Repository) Decide(ctx context.Context, requestID, actorID int64, decision, note string) (DecisionResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return DecisionResult{}, err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
			slog.Error("tx rollback failed", "err", err)
		}
	}()
	var req Request
	err = tx.QueryRow(ctx, `SELECT id,policy_id,module,document_id,company_id,amount,requester_id,current_step,status,submitted_at FROM approval_requests WHERE id=$1 FOR UPDATE`, requestID).Scan(&req.ID, &req.PolicyID, &req.Module, &req.DocumentID, &req.CompanyID, &req.Amount, &req.RequesterID, &req.CurrentStep, &req.Status, &req.SubmittedAt)
	if err != nil {
		return DecisionResult{}, err
	}
	if req.Status != StatusPending {
		return DecisionResult{}, ErrAlreadyDecided
	}
	// Rights may have changed since the request was made.
	var staff, own bool
	err = tx.QueryRow(ctx, `SELECT $3 IN (`+staffSQL+`), $3=$4 AND NOT (SELECT allow_requester FROM approval_policies WHERE id=$5)`, req.CompanyID, r.globalRoles, actorID, req.RequesterID, req.PolicyID).Scan(&staff, &own)
	if err != nil {
		return DecisionResult{}, err
	}
	if !staff {
		return DecisionResult{}, ErrNotAssigned
	}
	var assignmentID, stepID int64
	err = tx.QueryRow(ctx, `SELECT id,policy_step_id FROM approval_assignments WHERE request_id=$1 AND step_order=$2 AND approver_id=$3 AND status='PENDING' FOR UPDATE`, requestID, req.CurrentStep, actorID).Scan(&assignmentID, &stepID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DecisionResult{}, ErrNotAssigned
	}
	if err != nil {
		return DecisionResult{}, err
	}
	if own && decision == DecisionApprove {
		return DecisionResult{}, ErrOwnRequest
	}
	status := StatusApproved
	if decision == DecisionReject {
		status = StatusRejected
	}
	if _, err = tx.Exec(ctx, `UPDATE approval_assignments SET status=$2,updated_at=NOW() WHERE id=$1`, assignmentID, status); err != nil {
		return DecisionResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO approval_decisions(request_id,assignment_id,actor_id,decision,note) VALUES($1,$2,$3,$4,$5)`, requestID, assignmentID, actorID, decision, note); err != nil {
		return DecisionResult{}, err
	}
	result := DecisionResult{Request: req}
	if decision == DecisionReject {
		_, err = tx.Exec(ctx, `UPDATE approval_assignments SET status='CANCELLED',updated_at=NOW() WHERE request_id=$1 AND status='PENDING'`, requestID)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE approval_requests SET status='REJECTED',completed_at=NOW(),updated_at=NOW() WHERE id=$1`, requestID)
		}
		req.Status = StatusRejected
		result.Finalized = true
	} else {
		var required, approved int
		err = tx.QueryRow(ctx, `SELECT s.required_approvals,COUNT(a.id) FILTER(WHERE a.status='APPROVED') FROM approval_policy_steps s JOIN approval_assignments a ON a.policy_step_id=s.id AND a.request_id=$2 WHERE s.id=$1 GROUP BY s.required_approvals`, stepID, requestID).Scan(&required, &approved)
		if err != nil {
			return DecisionResult{}, err
		}
		if approved >= required {
			_, err = tx.Exec(ctx, `UPDATE approval_assignments SET status='CANCELLED',updated_at=NOW() WHERE request_id=$1 AND step_order=$2 AND status='PENDING'`, requestID, req.CurrentStep)
			if err != nil {
				return DecisionResult{}, err
			}
			var next int
			err = tx.QueryRow(ctx, `SELECT step_order FROM approval_policy_steps WHERE policy_id=$1 AND step_order>$2 ORDER BY step_order LIMIT 1`, req.PolicyID, req.CurrentStep).Scan(&next)
			if errors.Is(err, pgx.ErrNoRows) {
				_, err = tx.Exec(ctx, `UPDATE approval_requests SET status='APPROVED',completed_at=NOW(),updated_at=NOW() WHERE id=$1`, requestID)
				req.Status = StatusApproved
				result.Finalized = true
			} else if err == nil {
				_, err = tx.Exec(ctx, `UPDATE approval_requests SET current_step=$2,updated_at=NOW() WHERE id=$1`, requestID, next)
				if err == nil {
					_, err = tx.Exec(ctx, `UPDATE approval_assignments a SET due_at=NOW()+s.escalation_hours*INTERVAL '1 hour' FROM approval_policy_steps s WHERE s.id=a.policy_step_id AND a.request_id=$1 AND a.step_order=$2`, requestID, next)
				}
				req.CurrentStep = next
				result.Advanced = true
			} else {
				return DecisionResult{}, err
			}
		}
	}
	if err != nil {
		return DecisionResult{}, err
	}
	// Finalizers and notifiers act on result.Request, so it must carry the
	// post-decision status and step for every path, not only rejection.
	result.Request = req
	if err = tx.Commit(ctx); err != nil {
		return DecisionResult{}, err
	}
	if result.Advanced {
		result.AssignedTo = r.assigneesForStep(ctx, requestID, result.Request.CurrentStep)
	}
	return result, nil
}

// ListInbox returns what waits for the user, and the decisions of the user that
// did not reach their document. The pages of HR repeat those of their own.
func (r *Repository) ListInbox(ctx context.Context, userID int64) ([]Assignment, error) {
	rows, err := r.pool.Query(ctx, `SELECT a.id,a.request_id,a.policy_step_id,a.approver_id,a.delegated_from,a.step_order,a.status,r.module,p.name,s.name,r.document_id,r.amount,a.due_at,a.created_at,
			CASE WHEN r.status='PENDING' THEN '' ELSE r.status END
		FROM approval_assignments a JOIN approval_requests r ON r.id=a.request_id JOIN approval_policies p ON p.id=r.policy_id JOIN approval_policy_steps s ON s.id=a.policy_step_id
		WHERE a.approver_id=$1 AND ((a.status='PENDING' AND r.status='PENDING' AND a.step_order=r.current_step)
			OR (r.applied_at IS NULL AND r.status IN ('APPROVED','REJECTED') AND r.module IN ('PO','RFQ_AWARD','PAYROLL')
				AND a.id=(SELECT d.assignment_id FROM approval_decisions d WHERE d.request_id=r.id ORDER BY d.id DESC LIMIT 1)))
		ORDER BY a.created_at,a.id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Assignment, error) {
		var a Assignment
		err := row.Scan(&a.ID, &a.RequestID, &a.StepID, &a.ApproverID, &a.DelegatedFrom, &a.StepOrder, &a.Status, &a.Module, &a.PolicyName, &a.StepName, &a.DocumentID, &a.Amount, &a.DueAt, &a.CreatedAt, &a.Unapplied)
		return a, err
	})
}

// ListPolicies returns the policies that apply to the company: its own and the
// ones without a company.
func (r *Repository) ListPolicies(ctx context.Context, companyID int64) ([]Policy, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+policyColumns+` FROM approval_policies WHERE company_id=$1 OR company_id IS NULL ORDER BY is_active DESC,module,min_amount,name`, companyID)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Policy, error) { return scanPolicy(row) })
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Steps, err = r.loadSteps(ctx, r.pool, items[i].ID); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func (r *Repository) CreatePolicy(ctx context.Context, in CreatePolicyInput) (Policy, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Policy{}, err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
			slog.Error("tx rollback failed", "err", err)
		}
	}()
	// A named approver has to work in the company, or no document gets past the step.
	for _, s := range in.Steps {
		var works bool
		if s.ApproverUserID == nil {
			continue
		}
		if err := tx.QueryRow(ctx, `SELECT $3::bigint IN (`+staffSQL+`)`, in.CompanyID, r.globalRoles, *s.ApproverUserID).Scan(&works); err != nil {
			return Policy{}, err
		}
		if !works {
			return Policy{}, ErrNoApprovers
		}
	}
	p, err := scanPolicy(tx.QueryRow(ctx, `INSERT INTO approval_policies(name,module,company_id,min_amount,max_amount,created_by,allow_requester) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING `+policyColumns, in.Name, in.Module, in.CompanyID, in.MinAmount, in.MaxAmount, in.CreatedBy, in.AllowRequester))
	if err != nil {
		return Policy{}, err
	}
	for i, s := range in.Steps {
		order := s.Order
		if order == 0 {
			order = i + 1
		}
		if s.RequiredApprovals == 0 {
			s.RequiredApprovals = 1
		}
		err = tx.QueryRow(ctx, `INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id,approver_role_id,approver_manager,required_approvals,escalation_hours) VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, p.ID, order, s.Name, s.ApproverUserID, s.ApproverRoleID, s.ApproverManager, s.RequiredApprovals, s.EscalationHours).Scan(&s.ID)
		if err != nil {
			return Policy{}, err
		}
		s.PolicyID = p.ID
		s.Order = order
		p.Steps = append(p.Steps, s)
	}
	if err = tx.Commit(ctx); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// EscalateOverdue returns the assignments of the current steps that are overdue,
// and gives each another day.
func (r *Repository) EscalateOverdue(ctx context.Context) ([]Assignment, error) {
	rows, err := r.pool.Query(ctx, `UPDATE approval_assignments a SET due_at=NOW()+INTERVAL '24 hours',updated_at=NOW() FROM approval_requests r WHERE r.id=a.request_id AND r.status='PENDING' AND a.status='PENDING' AND a.step_order=r.current_step AND a.due_at<NOW() RETURNING a.id,a.request_id,a.approver_id,a.step_order,r.module,r.document_id,a.due_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Assignment, error) {
		var a Assignment
		err := row.Scan(&a.ID, &a.RequestID, &a.ApproverID, &a.StepOrder, &a.Module, &a.DocumentID, &a.DueAt)
		return a, err
	})
}

// FindDecidedRequest returns a request that has been decided, with its last
// decision: the one with that id, or the last one of the document.
func (r *Repository) FindDecidedRequest(ctx context.Context, id int64, module string, documentID int64) (Request, error) {
	var q Request
	err := r.pool.QueryRow(ctx, `SELECT r.id,r.policy_id,r.module,r.document_id,r.company_id,r.amount,r.requester_id,r.current_step,r.status,r.submitted_at,r.applied_at IS NOT NULL,COALESCE(d.actor_id,0),COALESCE(d.note,'')
		FROM approval_requests r LEFT JOIN LATERAL (SELECT actor_id,note FROM approval_decisions WHERE request_id=r.id ORDER BY id DESC LIMIT 1) d ON TRUE
		WHERE r.status IN ('APPROVED','REJECTED') AND (r.id=$1 OR ($1=0 AND r.module=$2 AND r.document_id=$3)) ORDER BY r.id DESC LIMIT 1`, id, module, documentID).
		Scan(&q.ID, &q.PolicyID, &q.Module, &q.DocumentID, &q.CompanyID, &q.Amount, &q.RequesterID, &q.CurrentStep, &q.Status, &q.SubmittedAt, &q.Applied, &q.DecidedBy, &q.Note)
	return q, err
}

// MarkApplied records that the document of a decided request knows the decision.
func (r *Repository) MarkApplied(ctx context.Context, requestID int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE approval_requests SET applied_at=NOW(),updated_at=NOW() WHERE id=$1 AND applied_at IS NULL`, requestID)
	return err
}

func (r *Repository) Staff(ctx context.Context, companyID int64) ([]Person, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,COALESCE(NULLIF(name,''),email) FROM users WHERE id IN (`+staffSQL+`) ORDER BY 2,1`, companyID, r.globalRoles)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Person])
}

// SetPolicyActive switches a policy of the company on or off; one that every
// company uses needs shared.
func (r *Repository) SetPolicyActive(ctx context.Context, policyID, companyID int64, shared, active bool) error {
	tag, err := r.pool.Exec(ctx, `UPDATE approval_policies SET is_active=$4,updated_at=NOW() WHERE id=$1 AND (company_id=$2 OR (company_id IS NULL AND $3))`, policyID, companyID, shared, active)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrInvalid
	}
	return err
}

func (r *Repository) CreateDelegation(ctx context.Context, in DelegationInput) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO approval_delegations(delegator_id,delegate_id,module,starts_at,ends_at) VALUES($1,$2,NULLIF($3,''),$4,$5)`, in.DelegatorID, in.DelegateID, in.Module, in.StartsAt, in.EndsAt)
	return err
}

func (r *Repository) FindPendingRequest(ctx context.Context, module string, documentID int64) (Request, error) {
	var q Request
	err := r.pool.QueryRow(ctx, `SELECT id,policy_id,module,document_id,company_id,amount,requester_id,current_step,status,submitted_at FROM approval_requests WHERE module=$1 AND document_id=$2 AND status='PENDING'`, module, documentID).Scan(&q.ID, &q.PolicyID, &q.Module, &q.DocumentID, &q.CompanyID, &q.Amount, &q.RequesterID, &q.CurrentStep, &q.Status, &q.SubmittedAt)
	return q, err
}
