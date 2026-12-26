//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// approvalSuite is a company whose buyer submits purchase orders under a policy
// that each test chooses, and another company.
type approvalSuite struct {
	*httpSuite
	company, other, supplier, buyer int64
	buyerClient                     *sweepClient
}

func newApprovalSuite(t *testing.T, profile string) *approvalSuite {
	f := &approvalSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	f.company, _, f.supplier = f.httpSuite.company("A")
	f.other, _, _ = f.httpSuite.company("B")
	f.buyer = f.user("buyer", f.company, "procurement.view", "procurement.edit", "approvals.inbox", "approvals.policy.admin")
	f.buyerClient = f.signIn("buyer")
	return f
}

// policy replaces the policies of the company by one with a single step.
func (f *approvalSuite) policy(allowRequester bool, required int, user, role *int64) int64 {
	f.exec(`UPDATE approval_policies SET is_active=FALSE WHERE company_id=$1`, f.company)
	id := f.id(`INSERT INTO approval_policies(name,module,company_id,created_by,allow_requester) VALUES('suite','PO',$1,$2,$3) RETURNING id`, f.company, f.buyer, allowRequester)
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id,approver_role_id,required_approvals,escalation_hours) VALUES($1,1,'one',$2,$3,$4,24)`, id, user, role, required)
	return id
}

func (f *approvalSuite) order() int64 {
	id := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'DRAFT',$3) RETURNING id`, f.suffix, f.supplier, f.company)
	f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,1,1)`, id, f.product(f.company, fmt.Sprintf("O%d-", id)))
	return id
}

func (f *approvalSuite) submit(order int64) {
	f.buyerClient.do(http.MethodPost, fmt.Sprintf("/procurement/pos/%d/submit", order), nil, nil)
}

func (f *approvalSuite) status(order int64) string {
	return f.text(`SELECT status::text FROM pos WHERE id=$1`, order)
}

func (f *approvalSuite) request(order int64) int64 {
	return f.id(`SELECT COALESCE(MAX(id),0) FROM approval_requests WHERE module='PO' AND document_id=$1 AND status<>'CANCELLED'`, order)
}

func (f *approvalSuite) decide(c *sweepClient, request int64, decision string) string {
	for range 5 { // what earlier steps have said
		c.do(http.MethodGet, "/approvals", nil, nil)
	}
	c.do(http.MethodPost, fmt.Sprintf("/approvals/%d/%s", request, decision), url.Values{"note": {"because"}}, nil)
	return c.do(http.MethodGet, "/approvals", nil, nil).Body.String()
}

// approver works in company and holds role as well.
func (f *approvalSuite) approver(name string, company, role int64) int64 {
	id := f.user(name, company, "approvals.inbox")
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, id, role)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, id, role)
	return id
}

// stranger tries to approve the order from the other company.
func (f *approvalSuite) stranger(order int64) int {
	_, c := f.everything("stranger", f.other)
	return c.do(http.MethodPost, fmt.Sprintf("/procurement/pos/%d/approve", order), nil, nil).Code
}

func (f *approvalSuite) role() *int64 {
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, "Approver "+f.suffix)
	return &role
}

// refresh does what the worker does every hour.
func (f *approvalSuite) refresh(profile string) {
	repo := approvals.NewRepository(f.pool)
	repo.SetAccess(nil, app.ScopesPermissions(profile))
	_, err := repo.Refresh(context.Background())
	require.NoError(f.t, err)
}

func TestNobodyApprovesTheirOwnRequest(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newApprovalSuite(t, profile)
			f.policy(false, 1, &f.buyer, nil)
			order := f.order()
			f.submit(order)
			require.Equal(t, "DRAFT", f.status(order), "an order that nobody can approve stays a draft")
			require.Zero(t, f.request(order))
			require.Contains(t, f.buyerClient.do(http.MethodGet, "/procurement/pos", nil, nil).Body.String(), "requester does not count")

			// The buyer does not choose who approves for them either.
			friend := f.user("friend", f.company, "approvals.inbox")
			f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day')`, f.buyer, friend)
			f.submit(order)
			require.Equal(t, "DRAFT", f.status(order))
			f.exec(`DELETE FROM approval_delegations WHERE delegator_id=$1`, f.buyer)

			// The company may allow it.
			f.policy(true, 1, &f.buyer, nil)
			f.submit(order)
			require.Equal(t, "APPROVAL", f.status(order))
			f.exec(`UPDATE approval_policies SET allow_requester=FALSE WHERE company_id=$1`, f.company)
			require.Contains(t, f.decide(f.buyerClient, f.request(order), "approve"), "cannot approve your own request")
			require.Equal(t, "APPROVAL", f.status(order), "the rule of the day counts")
			f.exec(`UPDATE approval_policies SET allow_requester=TRUE WHERE company_id=$1 AND is_active`, f.company)
			f.decide(f.buyerClient, f.request(order), "approve")
			require.Equal(t, "APPROVED", f.status(order))
		})
	}
}

func TestARoleApprovesInItsCompany(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newApprovalSuite(t, profile)
			role := f.role()
			one, two := f.approver("one", f.company, *role), f.approver("two", f.company, *role)
			elsewhere := f.approver("elsewhere", f.other, *role)
			retired := f.approver("retired", f.company, *role)
			f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, retired)
			f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, f.buyer, *role)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, f.company, f.buyer, *role)
			assigned := func(order int64) string {
				return f.text(`SELECT COALESCE(STRING_AGG(approver_id::text, ',' ORDER BY approver_id),'') FROM approval_assignments WHERE request_id=$1`, f.request(order))
			}

			// Two approvals from two people, neither of another company, retired, or
			// the requester.
			f.policy(false, 2, nil, role)
			order := f.order()
			f.submit(order)
			require.Equal(t, fmt.Sprintf("%d,%d", one, two), assigned(order))
			first, second := f.signIn("one"), f.signIn("two")
			f.decide(first, f.request(order), "approve")
			require.Contains(t, f.decide(first, f.request(order), "approve"), "not assigned to you", "one person counts once")
			require.Equal(t, "APPROVAL", f.status(order))
			require.NotContains(t, f.decide(f.signIn("elsewhere"), f.request(order), "approve"), "recorded")

			// Whoever has left the company does not decide any more.
			f.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '2 days', valid_to=NOW()-INTERVAL '1 day' WHERE user_id=$1`, two)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, f.other, two, *role)
			f.decide(second, f.request(order), "approve")
			require.Equal(t, "APPROVAL", f.status(order))
			f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2`, two, f.other)
			f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NULL WHERE user_id=$1`, two)
			f.decide(second, f.request(order), "approve")
			require.Equal(t, "APPROVED", f.status(order))

			// Neither does somebody whose role was taken away, or a delegate whose time
			// is over: whoever is responsible now is asked instead.
			f.policy(false, 1, nil, role)
			f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day')`, two, f.user("stand-in", f.company, "approvals.inbox"))
			order = f.order()
			f.submit(order)
			f.exec(`UPDATE approval_delegations SET is_active=FALSE WHERE delegator_id=$1`, two)
			f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=$2`, one, *role)
			f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2`, one, *role)
			f.decide(first, f.request(order), "approve")
			f.decide(f.signIn("stand-in"), f.request(order), "approve")
			require.Equal(t, "APPROVAL", f.status(order))
			f.refresh(profile)
			require.Equal(t, fmt.Sprint(two), f.text(`SELECT STRING_AGG(approver_id::text,',') FROM approval_assignments WHERE request_id=$1 AND status='PENDING'`, f.request(order)))
			f.decide(second, f.request(order), "approve")
			require.Equal(t, "APPROVED", f.status(order))
			f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, one, *role)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, f.company, one, *role)
			f.exec(`DELETE FROM approval_delegations WHERE delegator_id=$1`, two)

			// A role for one branch does not decide for the company where roles are
			// held in one.
			branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'Branch') RETURNING id`, f.company, "BR"+f.suffix)
			local := f.user("local", f.company, "approvals.inbox")
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) VALUES($1,$2,$3,$4)`, f.company, local, *role, branch)
			order = f.order()
			f.submit(order)
			require.NotContains(t, assigned(order), fmt.Sprint(local))

			// One approval each, also when the worker asks again: neither a delegate
			// named after approving, nor whoever let a delegate approve, adds another.
			friend := f.user("friend", f.company, "approvals.inbox")
			delegate := func(from, to int64) {
				f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day')`, from, to)
			}
			f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1`, local)
			f.exec(`DELETE FROM user_roles WHERE user_id=$1`, local)
			f.policy(false, 2, nil, role)
			order = f.order()
			f.submit(order)
			f.decide(first, f.request(order), "approve")
			delegate(one, friend)
			f.refresh(profile)
			f.decide(f.signIn("friend"), f.request(order), "approve")
			require.Equal(t, "APPROVAL", f.status(order), "approved, then delegated")
			require.Equal(t, fmt.Sprint(two), f.text(`SELECT STRING_AGG(approver_id::text,',') FROM approval_assignments WHERE request_id=$1 AND status='PENDING'`, f.request(order)))
			order = f.order()
			f.submit(order)
			f.decide(f.signIn("friend"), f.request(order), "approve")
			f.exec(`DELETE FROM approval_delegations WHERE delegator_id=$1`, one)
			f.refresh(profile)
			f.decide(first, f.request(order), "approve")
			require.Equal(t, "APPROVAL", f.status(order), "a delegate approved, then the delegation ended")
			f.decide(second, f.request(order), "approve")
			require.Equal(t, "APPROVED", f.status(order))
			f.policy(false, 1, nil, role)

			// Somebody who cannot open the approvals does not hold a document up.
			f.exec(`DELETE FROM role_permissions WHERE role_id=(SELECT role_id FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=$1 AND r.name=$2)`, one, "one-"+f.suffix)
			order = f.order()
			f.submit(order)
			require.Equal(t, fmt.Sprint(two), assigned(order))
			f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r, permissions p WHERE r.name=$1 AND p.name='approvals.inbox'`, "one-"+f.suffix)
			f.policy(false, 2, nil, role)

			// One delegate for both is one person, which is not enough.
			deputy := f.user("deputy", f.company, "approvals.inbox")
			for _, from := range []int64{one, two} {
				f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day')`, from, deputy)
			}
			order = f.order()
			f.submit(order)
			require.Equal(t, "DRAFT", f.status(order))
			f.exec(`UPDATE approval_delegations SET module='LEAVE' WHERE delegator_id=$1`, two)
			f.submit(order)
			require.Equal(t, fmt.Sprintf("%d,%d", two, deputy), assigned(order))

			// A delegate of another company is not one.
			f.exec(`UPDATE approval_delegations SET delegate_id=$2 WHERE delegator_id=$1`, one, elsewhere)
			order = f.order()
			f.submit(order)
			require.Equal(t, fmt.Sprintf("%d,%d", one, two), assigned(order))
		})
	}
}

// TestADecisionReachesItsOrder: submitting is one step however often it is
// pressed, and a decision that did not arrive is repeated by whoever took it.
func TestADecisionReachesItsOrder(t *testing.T) {
	f := newApprovalSuite(t, "full")
	boss := f.user("boss", f.company, "approvals.inbox")
	f.policy(false, 1, &boss, nil)
	order := f.order()
	// Left behind by an attempt of an earlier release that failed half-way.
	f.exec(`INSERT INTO approval_requests(policy_id,module,document_id,company_id,amount,requester_id,status) SELECT id,'PO',$1,company_id,1,$2,'PENDING' FROM approval_policies WHERE company_id=$3 AND is_active`, order, f.buyer, f.company)
	var wg sync.WaitGroup
	for range 6 {
		c := f.signIn("buyer")
		wg.Go(func() { c.do(http.MethodPost, fmt.Sprintf("/procurement/pos/%d/submit", order), nil, nil) })
	}
	wg.Wait()
	require.Equal(t, "APPROVAL", f.status(order))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM approval_requests WHERE document_id=$1 AND module='PO' AND status='PENDING'`, order))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM approval_assignments WHERE request_id=$1`, f.request(order)))

	c := f.signIn("boss")
	for decision, want := range map[string]string{"approve": "APPROVED", "reject": "CANCELLED"} {
		order := f.order()
		f.submit(order)
		request := f.request(order)
		f.exec(`UPDATE pos SET status='DRAFT' WHERE id=$1`, order) // it moves under the decision
		page := f.decide(c, request, decision)
		require.Contains(t, page, "applying the result failed")
		require.Contains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), "but the document does not know yet")
		f.exec(`UPDATE pos SET status='APPROVAL' WHERE id=$1`, order)
		opposite := map[string]string{"approve": "reject", "reject": "approve"}[decision]
		f.decide(c, request, opposite)
		f.decide(f.buyerClient, request, decision)
		require.Equal(t, "APPROVAL", f.status(order), "neither another decision nor another person")
		require.NotContains(t, f.decide(c, request, decision), "does not know yet")
		require.Equal(t, want, f.status(order))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM approval_requests WHERE id=$1 AND applied_at IS NOT NULL`, request))
	}

	// Only the last request of an order counts. An older decision that never
	// arrived says nothing about it any more.
	order = f.order()
	f.submit(order)
	old := f.request(order)
	f.exec(`UPDATE pos SET status='DRAFT' WHERE id=$1`, order)
	f.decide(c, old, "reject")
	require.Contains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), fmt.Sprintf("/approvals/%d/reject", old))
	f.submit(order)
	require.Greater(t, f.request(order), old)
	require.NotContains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), fmt.Sprintf("/approvals/%d/reject", old))
	f.decide(c, old, "reject")
	require.Equal(t, "APPROVAL", f.status(order))

	// The page of the order repeats it in the name of whoever decided.
	order = f.order()
	f.submit(order)
	request := f.request(order)
	f.exec(`UPDATE pos SET status='DRAFT' WHERE id=$1`, order)
	f.decide(c, request, "approve")
	f.exec(`UPDATE pos SET status='APPROVAL' WHERE id=$1`, order)
	require.Equal(t, http.StatusNotFound, f.stranger(order))
	f.user("clerk", f.company, "procurement.view", "procurement.edit")
	f.signIn("clerk").do(http.MethodPost, fmt.Sprintf("/procurement/pos/%d/approve", order), nil, nil)
	require.Equal(t, fmt.Sprint("APPROVED ", boss), f.text(`SELECT status::text||' '||approved_by FROM pos WHERE id=$1`, order))
}

// TestARequestWithoutACompanyIsDecidedOnThePageOfItsOrder: an earlier release asked without naming one. Somebody who works
// in the company of the order decides about it there, and nobody else.
func TestARequestWithoutACompanyIsDecidedOnThePageOfItsOrder(t *testing.T) {
	f := newApprovalSuite(t, "full")
	boss := f.user("boss", f.company, "procurement.view", "procurement.edit", "approvals.inbox")
	f.user("stranger", f.other, "procurement.view", "procurement.edit")
	c, away := f.signIn("boss"), f.signIn("stranger")
	f.policy(false, 1, &boss, nil)
	for action, status := range map[string]string{"approve": "APPROVED", "reject": "CANCELLED"} {
		order := f.order()
		f.submit(order)
		f.exec(`UPDATE approval_requests SET company_id=NULL WHERE id=$1`, f.request(order))
		path := fmt.Sprintf("/procurement/pos/%d/%s", order, action)
		require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, path, url.Values{"note": {"x"}}, nil).Code)
		require.Equal(t, "APPROVAL", f.status(order))
		_, said := c.tell(path, url.Values{"note": {"because"}})
		require.Equal(t, status, f.status(order), messages(said))
	}
}

func TestAPolicyIsWrittenOnThePage(t *testing.T) {
	f := newApprovalSuite(t, "v0.10-core")
	const page = "/approvals/policies"
	c := f.buyerClient
	role := f.role()
	f.approver("one", f.company, *role)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM role_permissions WHERE role_id=$1`, *role))
	outsider := f.user("outsider", f.other)
	form := func(change url.Values) url.Values {
		v := url.Values{"name": {"P" + f.suffix}, "module": {"PO"}, "min_amount": {"0"}, "step_name": {"First", "", "Second"}, "approver_kind": {"role", "user", "user"},
			"approver_role_id": {fmt.Sprint(*role), "", ""}, "approver_user_id": {"", "", fmt.Sprint(f.buyer)}, "required_approvals": {"2", "1", "1"}, "escalation_hours": {"24", "", ""}}
		for k, x := range change {
			v[k] = x
		}
		return v
	}
	stored := func() string {
		return f.text(`SELECT COALESCE(STRING_AGG(p.is_active||' '||p.allow_requester||' '||s.step_order||' '||s.name||' '||s.required_approvals||' '||COALESCE(s.escalation_hours,0), ', ' ORDER BY p.id,s.step_order),'') FROM approval_policies p JOIN approval_policy_steps s ON s.policy_id=p.id WHERE p.company_id=$1`, f.company)
	}
	for reason, change := range map[string]url.Values{
		"not enough approvers": {"approver_user_id": {"", "", fmt.Sprint(outsider)}},
		"Check the form":       {"approver_role_id": {"", "", ""}},
		"plain number":         {"max_amount": {"NaN"}},
	} {
		c.do(http.MethodPost, page, form(change), nil)
		require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), reason)
		require.Empty(t, stored())
	}
	c.do(http.MethodPost, page, form(nil), nil)
	require.Empty(t, stored(), "a role that cannot open approvals approves nothing")
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='approvals.inbox'`, *role)
	c.do(http.MethodPost, page, form(nil), nil)
	require.Equal(t, "true false 1 First 2 24, true false 2 Second 1 0", stored())
	body := c.do(http.MethodGet, page, nil, nil).Body.String()
	require.NotContains(t, body, f.email("outsider"))
	require.NotContains(t, body, ">outsider<", "people of other companies are not offered")
	require.Contains(t, body, `<option value="PAYROLL">`)

	policy := f.id(`SELECT id FROM approval_policies WHERE company_id=$1`, f.company)
	off := url.Values{"policy_id": {fmt.Sprint(policy)}, "active": {"false"}}
	f.user("theirs", f.other, "approvals.policy.admin")
	f.signIn("theirs").do(http.MethodPost, page, off, nil)
	require.Contains(t, stored(), "true")
	c.do(http.MethodPost, page, off, nil)
	require.Equal(t, "false false 1 First 2 24, false false 2 Second 1 0", stored())
	c.do(http.MethodPost, page, url.Values{"policy_id": {fmt.Sprint(policy)}, "allow_requester": {"true"}}, nil)
	require.Equal(t, "false true 1 First 2 24, false true 2 Second 1 0", stored())
	shared := f.id(`INSERT INTO approval_policies(name,module,created_by) VALUES('everyone','SUITE',$1) RETURNING id`, f.buyer)
	c.do(http.MethodPost, page, url.Values{"policy_id": {fmt.Sprint(shared)}, "active": {"false"}}, nil)
	require.Equal(t, "true", f.text(`SELECT is_active::text FROM approval_policies WHERE id=$1`, shared), "one that serves every company takes more")
}

func TestOverdueStepsAreRemembered(t *testing.T) {
	f := newApprovalSuite(t, "full")
	boss := f.user("boss", f.company, "approvals.inbox")
	policy := f.policy(false, 1, &boss, nil)
	last := f.user("last", f.company, "approvals.inbox")
	f.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id,escalation_hours) VALUES($1,2,'two',$2,48)`, policy, last)
	order := f.order()
	f.submit(order)
	due := func(step int) string {
		return f.text(`SELECT COALESCE(ROUND(EXTRACT(EPOCH FROM due_at-NOW())/3600)::text,'none') FROM approval_assignments WHERE request_id=$1 AND step_order=$2`, f.request(order), step)
	}
	require.Equal(t, "24", due(1))
	require.Equal(t, "none", due(2), "its time starts when it is reached")
	f.exec(`UPDATE approval_assignments SET due_at=NOW()-INTERVAL '1 hour' WHERE request_id=$1 AND step_order=1`, f.request(order))
	repo := approvals.NewRepository(f.pool)
	overdue, err := repo.EscalateOverdue(context.Background())
	require.NoError(t, err)
	reminded := 0
	for _, a := range overdue {
		if a.RequestID == f.request(order) {
			reminded++
			require.Equal(t, boss, a.ApproverID)
			require.Equal(t, 1, a.StepOrder)
		}
	}
	require.Equal(t, 1, reminded)
	require.Equal(t, "24", due(1), "and again tomorrow")
	f.decide(f.signIn("boss"), f.request(order), "approve")
	require.Equal(t, "48", due(2))
}

// TestADelegateCountsForWhomTheyStandInToday: two approvals need two people's
// authority, also when somebody returns or loses the role between them.
func TestADelegateCountsForWhomTheyStandInToday(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newApprovalSuite(t, profile)
			role := f.role()
			anna, bert, carl := f.approver("anna", f.company, *role), f.approver("bert", f.company, *role), f.approver("carl", f.company, *role)
			friend := f.user("friend", f.company, "approvals.inbox")
			f.policy(false, 2, nil, role)
			delegate := func(from, to int64) {
				f.exec(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day')`, from, to)
			}
			back := func(from int64) { f.exec(`DELETE FROM approval_delegations WHERE delegator_id=$1`, from) }
			pending := func(order int64) string {
				return f.text(`SELECT COALESCE(STRING_AGG(approver_id::text,',' ORDER BY approver_id),'') FROM approval_assignments WHERE request_id=$1 AND status='PENDING'`, f.request(order))
			}
			approve := func(name string, order int64) { f.decide(f.signIn(name), f.request(order), "approve") }

			// The friend stands in for two, and one of them is back.
			delegate(anna, friend)
			delegate(carl, friend)
			order := f.order()
			f.submit(order)
			back(anna)
			approve("friend", order) // which is for Carl now
			f.refresh(profile)
			require.Equal(t, fmt.Sprintf("%d,%d", anna, bert), pending(order))
			back(carl)
			f.refresh(profile)
			approve("carl", order)
			require.Equal(t, "APPROVAL", f.status(order), "Carl and his own delegate are one")
			approve("anna", order)
			require.Equal(t, "APPROVED", f.status(order))

			// Carl stands in for Anna and holds the role himself, until he does not.
			delegate(anna, carl)
			order = f.order()
			f.submit(order)
			f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=$2`, carl, *role)
			f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2`, carl, *role)
			approve("carl", order) // which is for Anna now
			back(anna)
			f.refresh(profile)
			approve("anna", order)
			require.Equal(t, "APPROVAL", f.status(order), "Anna and her delegate are one")
			approve("bert", order)
			require.Equal(t, "APPROVED", f.status(order))
			f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, carl, *role)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, f.company, carl, *role)

			// Bert is away; so is his delegate Carl, who has one of his own.
			delegate(bert, carl)
			delegate(carl, friend)
			order = f.order()
			f.submit(order)
			require.Equal(t, fmt.Sprintf("%d,%d,%d", anna, bert, friend), pending(order))
			approve("friend", order)
			approve("bert", order)
			require.Equal(t, "APPROVED", f.status(order))
		})
	}
}

// TestAnOldPayrollDecisionDoesNotTouchNewFigures: a run that was rejected is
// calculated and submitted again. Repeating the rejection, or an approval of the
// figures before, must not move it.
func TestAnOldPayrollDecisionDoesNotTouchNewFigures(t *testing.T) {
	f := newPayrollSuite(t)
	f.setUp()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 10_000_000)
	f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
	run, path := f.run()
	clerk, c := f.c, f.boss
	submit := func() int64 {
		before := f.id(`SELECT COALESCE(MAX(id),0) FROM approval_requests`)
		seen := f.figures(path)
		for range 2 { // pressed twice
			clerk.do(http.MethodPost, path+"/submit", seen, nil)
		}
		request := f.id(`SELECT COALESCE(MAX(id),0) FROM approval_requests WHERE module='PAYROLL' AND document_id=$1`, run)
		require.Greater(t, request, before)
		require.Equal(t, fmt.Sprint("APPROVAL ", request), f.text(`SELECT status||' '||approval_request_id FROM payroll_runs WHERE id=$1`, run))
		return request
	}
	status := func() string { return f.text(`SELECT status FROM payroll_runs WHERE id=$1`, run) }
	first := submit()
	f.decide(c, first, "reject")
	require.Equal(t, "DRAFT", status())
	f.exec(`UPDATE approval_requests SET applied_at=NULL WHERE id=$1`, first) // as an earlier release leaves it
	second := submit()
	require.NotContains(t, c.do(http.MethodGet, "/approvals", nil, nil).Body.String(), "does not know yet")
	f.decide(c, first, "reject")
	require.Equal(t, "APPROVAL", status(), "the figures of the second request")

	// Approved while it could not be posted, corrected, and submitted again.
	f.exec(`UPDATE payroll_runs SET status='DRAFT' WHERE id=$1`, run)
	require.Contains(t, f.decide(c, second, "approve"), "applying the result failed")
	third := submit()
	f.decide(c, second, "approve")
	require.Equal(t, "APPROVAL", status())
	require.Equal(t, "PENDING", f.text(`SELECT status FROM approval_requests WHERE id=$1`, third))
}

// TestRealisticManagersCanApprove: the demo data has somebody to send leave to.
func TestRealisticManagersCanApprove(t *testing.T) {
	f := newHTTPSuite(t)
	repo := approvals.NewRepository(f.pool)
	repo.SetAccess(nil, true)
	rows, err := f.pool.Query(context.Background(), `SELECT DISTINCT e.company_id,m.user_id FROM hr_employees e JOIN hr_employees m ON m.id=e.manager_id WHERE e.status='ACTIVE'`)
	require.NoError(t, err)
	type report struct{ Company, Manager int64 }
	reports, err := pgx.CollectRows(rows, pgx.RowToStructByPos[report])
	require.NoError(t, err)
	require.NotEmpty(t, reports)
	for _, r := range reports {
		staff, err := repo.Staff(context.Background(), r.Company)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(staff, func(p approvals.Person) bool { return p.ID == r.Manager }), "user %d in company %d", r.Manager, r.Company)
	}
}

// TestWhoeverIsAwayNamesSomebody: naming a deputy needs no access to the policies, can be ended, and is
// nobody else's to end.
func TestWhoeverIsAwayNamesSomebody(t *testing.T) {
	f := newPayrollSuite(t)
	f.setUp()
	f.employee("E1", "Ayu", f.pay.AddDate(-3, 0, 0), 8_000_000)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur,users u,permissions p WHERE u.id=ur.user_id AND u.email=$1 AND p.name='approvals.delegate'`, f.email("boss"))
	deputy := f.user("deputy", f.company, "approvals.inbox", "approvals.delegate")
	boss, stand := f.signIn("boss"), f.signIn("deputy")
	require.Equal(t, http.StatusForbidden, boss.do(http.MethodGet, "/approvals/policies", nil, nil).Code)
	page := func(c *sweepClient) string { return c.do(http.MethodGet, "/approvals", nil, nil).Body.String() }
	require.NotContains(t, page(boss), `href="/approvals/policies"`)
	require.NotContains(t, page(boss), ">boss<", "nobody names themselves")
	until := shared.BusinessToday().AddDate(0, 0, 3).Format(time.DateOnly)
	code, said := boss.tell("/approvals/delegations", url.Values{"delegate_id": {fmt.Sprint(deputy)}, "ends_at": {until}})
	require.Equal(t, http.StatusSeeOther, code)
	require.Contains(t, said, "Delegation created")
	delegation := f.id(`SELECT id FROM approval_delegations WHERE delegate_id=$1`, deputy)
	stand.do(http.MethodPost, "/approvals/delegations", url.Values{"delegation_id": {fmt.Sprint(delegation)}}, nil)
	require.Equal(t, "true", f.text(`SELECT is_active::text FROM approval_delegations WHERE id=$1`, delegation))

	// The deputy decides now, and the boss again after ending it.
	submit := func() int64 {
		f.press("/payroll", url.Values{"period_id": {fmt.Sprint(f.id(`SELECT id FROM payroll_periods WHERE company_id=$1`, f.company))}})
		run, path := f.run()
		f.press(path+"/submit", f.figures(path))
		return f.id(`SELECT approval_request_id FROM payroll_runs WHERE id=$1`, run)
	}
	who := func(request int64) string {
		return f.text(`SELECT STRING_AGG(u.name,',') FROM approval_assignments a JOIN users u ON u.id=a.approver_id WHERE a.request_id=$1`, request)
	}
	first := submit()
	require.Equal(t, "deputy", who(first))
	f.decide(stand, first, "reject")
	boss.do(http.MethodPost, "/approvals/delegations", url.Values{"delegation_id": {fmt.Sprint(delegation)}}, nil)
	require.Contains(t, page(boss), "No delegations")
	_, path := f.run()
	f.press(path+"/submit", f.figures(path))
	require.Equal(t, "boss", who(f.id(`SELECT MAX(id) FROM approval_requests WHERE module='PAYROLL' AND company_id=$1`, f.company)))
}
