package approvals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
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
	checks         map[string]Check
}

// Check refuses the approval of a document that is not ready for it, on the transaction of the decision and before it is
// taken. A rejection is not asked about.
type Check func(ctx context.Context, tx pgx.Tx, request Request) error

// SetCheck asks check before a document of the module is approved.
func (r *Repository) SetCheck(module string, check Check) {
	if r.checks == nil {
		r.checks = map[string]Check{}
	}
	r.checks[module] = check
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

// currentAssignment is the condition that an assignment a counts now.
const currentAssignment = `a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())`

// staffSQL lists the active users who may work in company $1 ($2: roles that work
// in every company) and can open the approvals; $3 says that roles are held in a
// company. A request without a company takes any active user.
const staffSQL = `SELECT u.id FROM users u WHERE u.is_active AND ($1::bigint IS NULL
	OR EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND ` + currentAssignment + `)
	OR EXISTS (SELECT 1 FROM user_roles g JOIN roles r ON r.id=g.role_id WHERE g.user_id=u.id AND LOWER(r.name)=ANY(COALESCE($2::text[],'{}'))))
	AND EXISTS (SELECT 1 FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id AND p.name='` + shared.PermApprovalsInbox + `' WHERE
		rp.role_id IN (SELECT role_id FROM user_roles WHERE user_id=u.id AND NOT $3)
		OR rp.role_id IN (SELECT a.role_id FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND $3 AND ` + currentAssignment + `))`

// approversSQL turns a step into people: the named user ($4) or the holders of
// the role ($5), each replaced by a delegate, and each person once. A delegate who
// has a delegate too is away, and leaves it to the original. The requester
// ($6) is left out before that unless $7, so that nobody chooses who approves for
// them; so is who has had a say in the step ($9). A role held for one branch does
// not count for the company.
const approversSQL = `WITH staff AS (SELECT id FROM (` + staffSQL + `) s WHERE (id<>$6 OR $7) AND id<>ALL(COALESCE($9::bigint[],'{}')))
SELECT DISTINCT ON (approver) approver, delegator FROM (
	SELECT COALESCE(d.delegate_id,s.id) AS approver, CASE WHEN d.delegate_id IS NOT NULL THEN s.id END AS delegator
	FROM staff s
	LEFT JOIN LATERAL (SELECT d.delegate_id FROM approval_delegations d
		WHERE d.delegator_id=s.id AND d.is_active AND d.starts_at<=NOW() AND d.ends_at>=NOW() AND (d.module IS NULL OR d.module=$8)
		  AND d.delegate_id IN (SELECT id FROM staff)
		  AND NOT EXISTS (SELECT 1 FROM approval_delegations e WHERE e.delegator_id=d.delegate_id AND e.is_active AND e.starts_at<=NOW() AND e.ends_at>=NOW() AND (e.module IS NULL OR e.module=$8))
		ORDER BY d.starts_at DESC,d.id DESC LIMIT 1) d ON TRUE
	WHERE s.id=$4::bigint
	   OR ($3 AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=s.id AND a.role_id=$5::bigint AND a.branch_id IS NULL AND ($1::bigint IS NULL OR a.company_id=$1) AND ` + currentAssignment + `))
	   OR (NOT $3 AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id=s.id AND ur.role_id=$5::bigint))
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
		people, err := r.approvers(ctx, tx, policy, step, in, nil)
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

func (r *Repository) approvers(ctx context.Context, tx pgx.Tx, policy Policy, step PolicyStep, in Submission, spoken []int64) ([]resolvedUser, error) {
	user := step.ApproverUserID
	if step.ApproverManager {
		user = &in.ManagerID
	}
	rows, err := tx.Query(ctx, approversSQL, in.CompanyID, r.globalRoles, r.rolesInCompany, user, step.ApproverRoleID, in.RequesterID, policy.AllowRequester, in.Module, spoken)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (resolvedUser, error) {
		var u resolvedUser
		err := row.Scan(&u.userID, &u.delegatedFrom)
		return u, err
	})
}

// approversNow resolves the current step of a request again, and says whether the
// requester is among those left out. The manager of an employee is whoever was
// asked at the time.
func (r *Repository) approversNow(ctx context.Context, tx pgx.Tx, req Request) (people []resolvedUser, requesterLeftOut bool, err error) {
	policy, err := scanPolicy(tx.QueryRow(ctx, `SELECT `+policyColumns+` FROM approval_policies WHERE id=$1`, req.PolicyID))
	if err != nil {
		return nil, false, err
	}
	steps, err := r.loadSteps(ctx, tx, policy.ID)
	if err != nil {
		return nil, false, err
	}
	at := slices.IndexFunc(steps, func(s PolicyStep) bool { return s.Order == req.CurrentStep })
	if at < 0 {
		return nil, false, ErrInvalid
	}
	step := steps[at]
	in := Submission{Module: req.Module, CompanyID: req.CompanyID, RequesterID: req.RequesterID}
	if step.ApproverManager {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(delegated_from,approver_id) FROM approval_assignments WHERE request_id=$1 AND step_order=$2 ORDER BY id LIMIT 1`, req.ID, req.CurrentStep).Scan(&in.ManagerID); err != nil {
			return nil, false, err
		}
	}
	// Whoever approved this step already, for themselves or for somebody else, and
	// whoever let somebody approve for them, has used up their one approval.
	rows, err := tx.Query(ctx, `SELECT DISTINCT UNNEST(ARRAY_REMOVE(ARRAY[approver_id,delegated_from],NULL)) FROM approval_assignments WHERE request_id=$1 AND step_order=$2 AND status='APPROVED'`, req.ID, req.CurrentStep)
	if err != nil {
		return nil, false, err
	}
	spoken, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, false, err
	}
	if people, err = r.approvers(ctx, tx, policy, step, in, spoken); err != nil || len(people) > 0 {
		return people, !policy.AllowRequester, err
	}
	// Nobody is left whom the policy means. Somebody may have been named instead, see NameStandIn. Whoever named them
	// does not decide, also not for them while they are away, and neither does the requester, whatever the policy says:
	// it allows that only to those whom it names itself.
	rows, err = tx.Query(ctx, `SELECT user_id,named_by FROM approval_stand_ins WHERE request_id=$1 AND step_order=$2 ORDER BY user_id`, req.ID, req.CurrentStep)
	if err != nil {
		return nil, false, err
	}
	var named, namers []int64
	var instead, namedBy int64
	if _, err := pgx.ForEachRow(rows, []any{&instead, &namedBy}, func() error {
		named, namers = append(named, instead), append(namers, namedBy)
		return nil
	}); err != nil {
		return nil, false, err
	}
	// Two cannot let each other in either: whoever has named somebody for this step decides nothing in it.
	policy.AllowRequester = false
	for i := range named {
		found, err := r.approvers(ctx, tx, policy, PolicyStep{ApproverUserID: &named[i]}, in, slices.Concat(spoken, namers))
		if err != nil {
			return nil, false, err
		}
		for _, p := range found {
			if !slices.ContainsFunc(people, func(known resolvedUser) bool { return known.userID == p.userID }) {
				people = append(people, p)
			}
		}
	}
	return people, true, nil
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
	// Rights, delegations and the policy may have changed since the request was
	// made: only who would be asked today decides.
	people, own, err := r.approversNow(ctx, tx, req)
	if err != nil {
		return DecisionResult{}, err
	}
	at := slices.IndexFunc(people, func(u resolvedUser) bool { return u.userID == actorID })
	if own = own && actorID == req.RequesterID; at < 0 && (!own || decision == DecisionApprove) {
		if own {
			return DecisionResult{}, ErrOwnRequest
		}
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
	status := StatusApproved
	if decision == DecisionReject {
		status = StatusRejected
	} else if check := r.checks[req.Module]; check != nil {
		if err := check(ctx, tx, req); err != nil {
			return DecisionResult{}, err
		}
	}
	// For whom the actor decides may have changed since they were asked, and that
	// person has had their say with this.
	var delegator *int64
	if at >= 0 {
		delegator = people[at].delegatedFrom
	}
	if _, err = tx.Exec(ctx, `UPDATE approval_assignments SET status=$2,delegated_from=$3,updated_at=NOW() WHERE id=$1`, assignmentID, status, delegator); err != nil {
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
					_, err = r.refresh(ctx, tx, requestID) // who is responsible by now
				}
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
			OR (r.applied_at IS NULL AND r.status IN ('APPROVED','REJECTED') AND r.module IN ('PO','RFQ_AWARD','PAYROLL') AND `+latestRequest+`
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
	// A named approver has to work in the company, and a role has to open the
	// approvals, or no document gets past the step.
	for _, s := range in.Steps {
		var works bool
		if s.ApproverRoleID != nil {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id WHERE rp.role_id=$1 AND p.name=$2)`, *s.ApproverRoleID, shared.PermApprovalsInbox).Scan(&works); err != nil {
				return Policy{}, err
			}
			if !works {
				return Policy{}, ErrNoApprovers
			}
		}
		if s.ApproverUserID == nil {
			continue
		}
		if err := tx.QueryRow(ctx, `SELECT $4::bigint IN (`+staffSQL+`)`, in.CompanyID, r.globalRoles, r.rolesInCompany, *s.ApproverUserID).Scan(&works); err != nil {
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

// Refresh asks who is responsible for the current step of every pending request
// again: whoever took over a role or whose delegate is gone is asked, and whoever
// lost the right no longer is. It returns the new assignments. A step for which
// nobody is left stays as it is until there is somebody.
func (r *Repository) Refresh(ctx context.Context) ([]Assignment, error) {
	rows, err := r.pool.Query(ctx, `SELECT id FROM approval_requests WHERE status='PENDING' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	var added []Assignment
	for _, id := range ids {
		err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			found, err := r.refresh(ctx, tx, id)
			added = append(added, found...)
			return err
		})
		if err != nil {
			slog.WarnContext(ctx, "refresh approvers", slog.Int64("request_id", id), slog.Any("error", err))
		}
	}
	return added, nil
}

func (r *Repository) refresh(ctx context.Context, tx pgx.Tx, id int64) ([]Assignment, error) {
	var req Request
	err := tx.QueryRow(ctx, `SELECT id,policy_id,module,document_id,company_id,requester_id,current_step FROM approval_requests WHERE id=$1 AND status='PENDING' FOR UPDATE`, id).
		Scan(&req.ID, &req.PolicyID, &req.Module, &req.DocumentID, &req.CompanyID, &req.RequesterID, &req.CurrentStep)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // decided meanwhile
	}
	if err != nil {
		return nil, err
	}
	people, _, err := r.approversNow(ctx, tx, req)
	if err != nil || len(people) == 0 {
		return nil, err
	}
	asked := make([]int64, len(people))
	var added []Assignment
	for i, p := range people {
		asked[i] = p.userID
		tag, err := tx.Exec(ctx, `INSERT INTO approval_assignments(request_id,policy_step_id,step_order,approver_id,delegated_from,status,due_at)
			SELECT $1,s.id,s.step_order,$3,$4,'PENDING',NOW()+s.escalation_hours*INTERVAL '1 hour' FROM approval_policy_steps s WHERE s.policy_id=$2 AND s.step_order=$5
			ON CONFLICT (request_id,policy_step_id,approver_id) DO UPDATE SET status='PENDING',delegated_from=EXCLUDED.delegated_from,due_at=EXCLUDED.due_at,updated_at=NOW() WHERE approval_assignments.status='CANCELLED'`, id, req.PolicyID, p.userID, p.delegatedFrom, req.CurrentStep)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			added = append(added, Assignment{RequestID: id, ApproverID: p.userID, Module: req.Module, DocumentID: req.DocumentID, StepOrder: req.CurrentStep})
		}
	}
	_, err = tx.Exec(ctx, `UPDATE approval_assignments SET status='CANCELLED',updated_at=NOW() WHERE request_id=$1 AND step_order=$2 AND status='PENDING' AND approver_id<>ALL($3)`, id, req.CurrentStep, asked)
	return added, err
}

const waitingRequest = `SELECT r.id,r.policy_id,r.module,r.document_id,r.company_id,r.requester_id,r.current_step,r.submitted_at FROM approval_requests r WHERE r.company_id=$1 AND r.status='PENDING'`

func scanWaiting(row pgx.CollectableRow) (req Request, err error) {
	err = row.Scan(&req.ID, &req.PolicyID, &req.Module, &req.DocumentID, &req.CompanyID, &req.RequesterID, &req.CurrentStep, &req.SubmittedAt)
	return req, err
}

// Stuck lists the requests of a company that nobody can decide, the oldest first. It looks at the oldest 200.
func (r *Repository) Stuck(ctx context.Context, companyID int64) (stuck []Request, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, waitingRequest+` ORDER BY r.id LIMIT 200`, companyID)
		if err != nil {
			return err
		}
		waiting, err := pgx.CollectRows(rows, scanWaiting)
		if err != nil {
			return err
		}
		for _, req := range waiting {
			people, _, err := r.approversNow(ctx, tx, req)
			if err != nil {
				return err
			}
			if len(people) == 0 {
				stuck = append(stuck, req)
			}
		}
		return nil
	})
	return stuck, err
}

// NameStandIn lets somebody decide the current step of a request that nobody can decide. It returns whom to tell.
func (r *Repository) NameStandIn(ctx context.Context, companyID, requestID, userID, actorID int64, reason string) (asked []Assignment, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, waitingRequest+` AND r.id=$2 FOR UPDATE`, companyID, requestID)
		if err != nil {
			return err
		}
		req, err := pgx.CollectExactlyOneRow(rows, scanWaiting)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAlreadyDecided
		}
		if err != nil {
			return err
		}
		people, _, err := r.approversNow(ctx, tx, req)
		if err != nil {
			return err
		}
		if len(people) > 0 {
			return ErrNotStuck
		}
		if actorID == req.RequesterID { // nobody chooses who decides for them
			return ErrOwnStandIn
		}
		if _, err := tx.Exec(ctx, `INSERT INTO approval_stand_ins(request_id,step_order,user_id,named_by,reason) VALUES($1,$2,$3,$4,$5)
			ON CONFLICT(request_id,step_order,user_id) DO UPDATE SET named_by=EXCLUDED.named_by,reason=EXCLUDED.reason,created_at=NOW()`, requestID, req.CurrentStep, userID, actorID, reason); err != nil {
			return err
		}
		if people, _, err = r.approversNow(ctx, tx, req); err != nil {
			return err
		}
		if len(people) == 0 { // they may not decide here, or it is their own request
			return ErrStandIn
		}
		if asked, err = r.refresh(ctx, tx, requestID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "name_stand_in", Entity: "approval_request", EntityID: strconv.FormatInt(requestID, 10), Meta: map[string]any{"step": req.CurrentStep, "user_id": userID, "reason": reason}})
	})
	return asked, err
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

// latestRequest is the condition that no other request was made for the document
// of request r since. An older decision says nothing about the document any more.
const latestRequest = `NOT EXISTS (SELECT 1 FROM approval_requests l WHERE l.module=r.module AND l.document_id=r.document_id AND l.id>r.id)`

const decidedRequest = `SELECT r.id,r.policy_id,r.module,r.document_id,r.company_id,r.amount,r.requester_id,r.current_step,r.status,r.submitted_at,r.applied_at IS NOT NULL,COALESCE(d.actor_id,0),COALESCE(d.note,'')
	FROM approval_requests r LEFT JOIN LATERAL (SELECT actor_id,note FROM approval_decisions WHERE request_id=r.id ORDER BY id DESC LIMIT 1) d ON TRUE
	WHERE r.status IN ('APPROVED','REJECTED') AND ` + latestRequest

func scanDecided(row pgx.Row) (q Request, err error) {
	err = row.Scan(&q.ID, &q.PolicyID, &q.Module, &q.DocumentID, &q.CompanyID, &q.Amount, &q.RequesterID, &q.CurrentStep, &q.Status, &q.SubmittedAt, &q.Applied, &q.DecidedBy, &q.Note)
	return q, err
}

// FindDecidedRequest implements Store.
func (r *Repository) FindDecidedRequest(ctx context.Context, companyID int64, module string, documentID int64) (Request, error) {
	return scanDecided(r.pool.QueryRow(ctx, decidedRequest+` AND (r.company_id=$1 OR r.company_id IS NULL) AND r.module=$2 AND r.document_id=$3`, companyID, module, documentID))
}

// OwnDecision implements Store.
func (r *Repository) OwnDecision(ctx context.Context, actorID, requestID int64) (Request, error) {
	return scanDecided(r.pool.QueryRow(ctx, decidedRequest+` AND d.actor_id=$1 AND r.id=$2`, actorID, requestID))
}

// MarkApplied records that the document of a decided request knows the decision.
func (r *Repository) MarkApplied(ctx context.Context, request Request) error {
	_, err := r.pool.Exec(ctx, `UPDATE approval_requests SET applied_at=NOW(),updated_at=NOW() WHERE id=$1 AND company_id IS NOT DISTINCT FROM $2::bigint AND applied_at IS NULL`, request.ID, request.CompanyID)
	return err
}

func (r *Repository) Staff(ctx context.Context, companyID int64) ([]Person, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,COALESCE(NULLIF(name,''),email) FROM users WHERE id IN (`+staffSQL+`) ORDER BY 2,1`, companyID, r.globalRoles, r.rolesInCompany)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Person])
}

// SetPolicy switches a policy of the company, or whether it lets the requester
// approve; one that every company uses needs everyCompany.
func (r *Repository) SetPolicy(ctx context.Context, companyID int64, everyCompany bool, change PolicyChange) error {
	tag, err := r.pool.Exec(ctx, `UPDATE approval_policies SET is_active=COALESCE($4,is_active),allow_requester=COALESCE($5,allow_requester),updated_at=NOW() WHERE id=$1 AND (company_id=$2 OR (company_id IS NULL AND $3))`, change.PolicyID, companyID, everyCompany, change.Active, change.AllowRequester)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrInvalid
	}
	return err
}

func (r *Repository) CreateDelegation(ctx context.Context, in DelegationInput) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO approval_delegations(delegator_id,delegate_id,module,starts_at,ends_at) VALUES($1,$2,NULLIF($3,''),$4,$5) RETURNING id`, in.DelegatorID, in.DelegateID, in.Module, in.StartsAt, in.EndsAt).Scan(&id); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: in.CompanyID, ActorID: in.DelegatorID, Action: "approvals.delegated", Entity: "approval_delegation", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"delegate_id": in.DelegateID, "module": in.Module, "ends_at": in.EndsAt}})
	})
}

// Delegations implements Store.
func (r *Repository) Delegations(ctx context.Context, delegatorID int64) ([]Delegation, error) {
	rows, err := r.pool.Query(ctx, `SELECT d.id,COALESCE(NULLIF(u.name,''),u.email),COALESCE(d.module,''),d.ends_at FROM approval_delegations d JOIN users u ON u.id=d.delegate_id WHERE d.delegator_id=$1 AND d.is_active AND d.ends_at>=NOW() ORDER BY d.ends_at,d.id`, delegatorID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Delegation])
}

// EndDelegation implements Store.
func (r *Repository) EndDelegation(ctx context.Context, delegatorID, companyID, id int64) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE approval_delegations SET is_active=FALSE WHERE id=$1 AND delegator_id=$2 AND is_active`, id, delegatorID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: delegatorID, Action: "approvals.delegation_ended", Entity: "approval_delegation", EntityID: strconv.FormatInt(id, 10)})
	})
}

func (r *Repository) FindPendingRequest(ctx context.Context, companyID int64, module string, documentID int64) (Request, error) {
	var q Request
	err := r.pool.QueryRow(ctx, `SELECT id,policy_id,module,document_id,company_id,amount,requester_id,current_step,status,submitted_at FROM approval_requests WHERE module=$1 AND document_id=$2 AND (company_id=$3 OR company_id IS NULL) AND status='PENDING'`, module, documentID, companyID).Scan(&q.ID, &q.PolicyID, &q.Module, &q.DocumentID, &q.CompanyID, &q.Amount, &q.RequesterID, &q.CurrentStep, &q.Status, &q.SubmittedAt)
	return q, err
}
