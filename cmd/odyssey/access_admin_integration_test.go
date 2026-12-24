//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
)

// tell posts a form and returns the status, and the page it leads to with the
// message on it.
func (c *sweepClient) tell(path string, form url.Values) (int, string) {
	w := c.do(http.MethodPost, path, form, nil)
	if to := w.Header().Get("Location"); w.Code == http.StatusSeeOther {
		return w.Code, c.do(http.MethodGet, to, nil, http.Header{"Accept": {"text/html"}}).Body.String()
	}
	return w.Code, w.Body.String()
}

// role creates a role with permissions, held by nobody.
func (f *httpSuite) role(name string, permissions ...string) int64 {
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, name+"-"+f.suffix)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=ANY($2)`, role, permissions)
	return role
}

// works gives a role in a company, as an administrator would have.
func (f *httpSuite) works(user, company, role int64) {
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, user, role)
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, user, role)
}

var administrator = []string{"users.view", "users.edit", "permissions.assign", "permissions.review", "roles.view", "sales.customer.view"}

func (f *httpSuite) rolesOf(user int64) string {
	return f.text(`SELECT COALESCE((SELECT STRING_AGG(r.name,',' ORDER BY r.name) FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=$1),'')||' | '||
		COALESCE((SELECT STRING_AGG(c.name||':'||r.name,',' ORDER BY c.name,r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id JOIN companies c ON c.id=a.company_id
			WHERE a.user_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())),'')`, user)
}

func onBothProfiles(t *testing.T, test func(t *testing.T, f *httpSuite, inCompany bool)) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) { test(t, newHTTPSuiteFor(t, profile), profile == "v0.11-finance") })
	}
}

func TestRolesAreGivenAndTaken(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		boss := f.user("boss", ours, administrator...)
		f.user("clerk", ours, "users.view")
		worker, both, stranger := f.user("worker", ours), f.user("both", ours), f.user("stranger", theirs)
		f.works(both, theirs, f.role("elsewhere"))
		nobody := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','nobody') RETURNING id`, f.email("nobody"))
		small, big := f.role("small", "sales.customer.view"), f.role("big", "sales.customer.view", "finance.gl.edit")
		c := f.signIn("boss")

		// The list, and who can be opened.
		list := c.do(http.MethodGet, "/users", nil, nil).Body.String()
		require.Contains(t, list, f.email("worker"))
		require.Contains(t, list, f.email("both"))
		for _, name := range []string{"stranger", "nobody"} {
			require.NotContains(t, list, f.email(name))
		}
		path := func(user int64) string { return fmt.Sprintf("/access/users/%d", user) }
		for user, code := range map[int64]int{worker: 200, both: 200, boss: 200, stranger: 404, nobody: 404, 987654321: 404} {
			require.Equal(t, code, c.do(http.MethodGet, path(user), nil, nil).Code, user)
		}
		page := c.do(http.MethodGet, path(worker), nil, nil).Body.String()
		require.Contains(t, page, fmt.Sprintf(`<option value="%d">small`, small))
		require.NotContains(t, page, fmt.Sprintf(`<option value="%d">big`, big), "a role with more rights is not offered")

		give := func(c *sweepClient, user, role int64, more ...string) (int, string) {
			form := url.Values{"role_id": {fmt.Sprint(role)}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			return c.tell(path(user)+"/roles", form)
		}
		sales := func(name string) int {
			return f.signIn(name).do(http.MethodGet, "/sales/customers", nil, nil).Code
		}
		require.Equal(t, http.StatusForbidden, sales("worker"))
		_, page = give(c, worker, small)
		require.Contains(t, page, "Role given")
		require.Equal(t, http.StatusOK, sales("worker"))
		require.Contains(t, f.rolesOf(worker), "small-"+f.suffix+",")
		before := f.rolesOf(worker)

		_, page = give(c, worker, small)
		require.Contains(t, page, "holds that role already")
		_, page = give(c, worker, big)
		require.Contains(t, page, "rights that you do not hold")
		_, page = give(c, worker, 987654321)
		require.Contains(t, page, "Choose a role that exists")
		_, page = give(c, boss, f.role("tiny"))
		require.Contains(t, page, "changed by another administrator")
		branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,'X'||$2,'Theirs') RETURNING id`, theirs, f.suffix)
		_, page = give(c, worker, f.role("branch"), "branch_id", fmt.Sprint(branch))
		require.Contains(t, page, "Check the form")
		_, page = give(c, worker, f.role("past"), "until", "2020-01-01")
		require.Contains(t, page, "Check the form")
		code, _ := give(c, stranger, small)
		require.Equal(t, http.StatusNotFound, code)
		code, _ = give(f.signIn("clerk"), worker, small)
		require.Equal(t, http.StatusForbidden, code)
		require.Equal(t, before, f.rolesOf(worker))

		// Where a role counts in every company, giving one here gives it there.
		_, page = give(c, both, small)
		if inCompany {
			require.Contains(t, page, "Role given")
		} else {
			require.Contains(t, page, "company you do not administer")
			require.NotContains(t, f.rolesOf(both), "small")
		}

		// The older addresses keep the same rules.
		script := func(role, user int64) int {
			return c.sendJSON(http.MethodPost, "/permissions/scoped-assignments", fmt.Sprintf(`{"user_id":%d,"role_id":%d}`, user, role)).Code
		}
		require.Equal(t, http.StatusForbidden, script(big, worker))
		require.Equal(t, http.StatusForbidden, script(small, boss))
		require.Equal(t, http.StatusNotFound, script(small, stranger))
		require.Equal(t, http.StatusConflict, script(small, worker))
		require.Equal(t, http.StatusCreated, script(f.role("empty"), worker))

		// Taking one away.
		held := func(user, role int64) int64 {
			return f.id(`SELECT COALESCE(MAX(id),0) FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2`, user, role)
		}
		end := func(c *sweepClient, assignment int64) (int, string) {
			return c.tell(fmt.Sprintf("/access/assignments/%d/end", assignment), url.Values{"person": {fmt.Sprint(worker)}})
		}
		f.works(worker, ours, big)
		_, page = end(c, held(worker, big))
		require.Contains(t, page, "rights that you do not hold")
		code, _ = end(c, f.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1`, stranger))
		require.Equal(t, http.StatusNotFound, code)
		code, _ = end(f.signIn("clerk"), held(worker, small))
		require.Equal(t, http.StatusForbidden, code)
		_, page = end(c, f.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1`, boss))
		require.Contains(t, page, "changed by another administrator")
		require.Contains(t, f.rolesOf(worker), "small")
		f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=$2`, worker, big)
		f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2`, worker, big)
		_, page = end(c, held(worker, small))
		require.Contains(t, page, "Role ended")
		require.NotContains(t, f.rolesOf(worker), "small")
		require.Equal(t, http.StatusForbidden, sales("worker"))
		require.Equal(t, http.StatusNoContent, c.sendJSON(http.MethodDelete, fmt.Sprintf("/permissions/scoped-assignments/%d", f.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=(SELECT id FROM roles WHERE name=$2)`, worker, "empty-"+f.suffix)), "").Code)
		require.Equal(t, "2 2", f.text(`SELECT COUNT(*) FILTER (WHERE action='users.role_given')||' '||COUNT(*) FILTER (WHERE action='users.role_ended') FROM audit_logs WHERE entity='user' AND entity_id=$1::text AND actor_id=$2`, fmt.Sprint(worker), boss))
	})
}

func TestAccountsAreChangedOnlyByWhoAdministersThem(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		f.user("boss", ours, administrator...)
		f.user("clerk", ours, "users.view", "permissions.assign")
		worker, both, chief := f.user("worker", ours, "sales.customer.view"), f.user("both", ours), f.user("chief", ours, "finance.gl.edit")
		f.works(both, theirs, f.role("elsewhere"))
		stranger := f.user("stranger", theirs)
		c := f.signIn("boss")
		account := func(c *sweepClient, user int64, action string, more ...string) (int, string) {
			form := url.Values{"action": {action}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			return c.tell(fmt.Sprintf("/access/users/%d", user), form)
		}
		state := func(user int64) string {
			return f.text(`SELECT name||' '||email||' '||is_active||' '||session_epoch||' '||password_hash FROM users WHERE id=$1`, user)
		}
		for user, why := range map[int64]string{both: "company you do not administer", chief: "rights that you do not hold", f.id(`SELECT id FROM users WHERE email=$1`, f.email("boss")): "changed by another administrator"} {
			before := state(user)
			for _, action := range []string{"rename", "close", "password"} {
				_, page := account(c, user, action, "name", "x", "email", "x@example.com")
				require.Contains(t, page, why, action)
			}
			require.Equal(t, before, state(user))
		}
		before := state(worker)
		code, _ := account(f.signIn("clerk"), worker, "password")
		require.Equal(t, http.StatusForbidden, code)
		code, _ = account(c, stranger, "password")
		require.Equal(t, http.StatusNotFound, code)
		_, page := account(c, worker, "rename", "name", "Worker", "email", strings.ToUpper(f.email("both")))
		require.Contains(t, page, "This email has an account already")
		_, page = account(c, worker, "rename", "name", "Worker", "email", "no address")
		require.Contains(t, page, "Check the form")
		_, page = account(c, worker, "")
		require.Contains(t, page, "Check the form")
		require.Equal(t, before, state(worker))
		_, page = account(c, worker, "rename", "name", "New Name", "email", f.email("worker"))
		require.Contains(t, page, "New Name")

		// Closing ends the session at once, and opening again does not bring it back.
		session := f.signIn("worker")
		account(c, worker, "close")
		require.False(t, signedIn(session))
		code, _ = f.password(f.browser(), "worker", suitePassword)
		require.Equal(t, http.StatusBadRequest, code)
		account(c, worker, "reopen")
		require.False(t, signedIn(session))

		// A new password is shown once. Its owner chooses another before anything else.
		session = f.signIn("worker")
		w := c.do(http.MethodPost, fmt.Sprintf("/access/users/%d", worker), url.Values{"action": {"password"}}, nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		password := regexp.MustCompile(`<code>([A-Z2-7]{5}(?:-[A-Z2-7]{5}){3})</code>`).FindStringSubmatch(w.Body.String())
		require.NotNil(t, password)
		require.NotContains(t, c.do(http.MethodGet, fmt.Sprintf("/access/users/%d", worker), nil, nil).Body.String(), password[1])
		require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM audit_logs WHERE meta::text LIKE '%'||$1||'%'`, password[1]))
		require.False(t, signedIn(session))
		code, _ = f.password(f.browser(), "worker", suitePassword)
		require.Equal(t, http.StatusBadRequest, code)
		owner := f.browser()
		code, _ = f.password(owner, "worker", password[1])
		require.Equal(t, http.StatusSeeOther, code)
		sales := owner.do(http.MethodGet, "/sales/customers", nil, http.Header{"Accept": {"text/html"}})
		require.Equal(t, []any{http.StatusSeeOther, "/settings"}, []any{sales.Code, sales.Header().Get("Location")})
		require.Equal(t, http.StatusForbidden, owner.do(http.MethodGet, "/api/me", nil, nil).Code)
		settings := owner.do(http.MethodGet, "/settings", nil, http.Header{"Accept": {"text/html"}}).Body.String()
		require.Contains(t, settings, "Somebody else made your password")
		owner.csrf = csrfInput.FindStringSubmatch(settings)[1]
		_, page = owner.tell("/settings/security/password", url.Values{"current_password": {password[1]}, "new_password": {password[1]}, "confirm_password": {password[1]}})
		require.Contains(t, page, "has to differ")
		require.Contains(t, page, "Somebody else made your password")
		owner.do(http.MethodPost, "/settings/security/password", url.Values{"current_password": {password[1]}, "new_password": {"my-own-password-3"}, "confirm_password": {"my-own-password-3"}}, nil)
		require.Equal(t, http.StatusOK, owner.do(http.MethodGet, "/sales/customers", nil, http.Header{"Accept": {"text/html"}}).Code)
		require.Equal(t, "users.closed,users.password_reset,users.renamed,users.reopened", f.text(`SELECT STRING_AGG(DISTINCT action,',' ORDER BY action) FROM audit_logs WHERE entity='user' AND entity_id=$1::text`, fmt.Sprint(worker)))

		// Whoever is created on the page has a password somebody else knows, too.
		f.exec(`UPDATE users SET password_change_required=FALSE WHERE id=$1`, worker)
		w = c.do(http.MethodPost, "/users", url.Values{"name": {"Fresh"}, "email": {f.email("fresh")}, "password": {"first-password-1"}, "password_confirm": {"first-password-1"}, "role_id": {fmt.Sprint(f.role("fresh"))}}, nil)
		require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
		require.Equal(t, "true", f.text(`SELECT password_change_required::text FROM users WHERE email=$1`, f.email("fresh")))
		w = c.do(http.MethodPost, "/users", url.Values{"name": {"Fresh"}, "email": {strings.ToUpper(f.email("fresh"))}, "password": {"first-password-1"}, "password_confirm": {"first-password-1"}, "role_id": {fmt.Sprint(f.role("fresh2"))}}, nil)
		require.NotEqual(t, http.StatusSeeOther, w.Code, "the same address in other letters is the same person")
	})
}

// TestRightsInABranchAreNotPassedOnForTheCompany: on the profile that knows
// branches, rights held in one are not rights of the company.
func TestRightsInABranchAreNotPassedOnForTheCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	branch := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,'B'||$2,'Branch') RETURNING id`, company, f.suffix)
	boss := f.user("boss", company, administrator...)
	worker := f.user("worker", company)
	ledger := f.role("ledger", "finance.gl.edit")
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) VALUES($1,$2,$3,$4)`, company, boss, ledger, branch)
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, boss, ledger)
	c := f.signIn("boss")
	_, _ = c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(company)}, "branch_id": {fmt.Sprint(branch)}})
	_, page := c.tell(fmt.Sprintf("/access/users/%d/roles", worker), url.Values{"role_id": {fmt.Sprint(ledger)}})
	require.Contains(t, page, "rights that you do not hold")
	w := c.do(http.MethodPost, "/users", url.Values{"name": {"Fresh"}, "email": {f.email("fresh")}, "password": {"first-password-1"}, "password_confirm": {"first-password-1"}, "role_id": {fmt.Sprint(ledger)}}, nil)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM users WHERE email=$1`, f.email("fresh")))
}

func TestAnAccessReviewTakesTheRolesAway(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		boss := f.user("boss", ours, administrator...)
		f.user("other", theirs, administrator...)
		both := f.user("both", ours, "sales.customer.view")
		elsewhere := f.role("elsewhere")
		f.works(both, theirs, elsewhere)
		second := f.role("second", "finance.gl.edit")
		f.works(both, ours, second)
		f.works(boss, ours, f.role("spare"))
		c := f.signIn("boss")
		open := func(user int64, key string) (int64, string) {
			_, page := c.tell("/access/reviews", url.Values{"person": {fmt.Sprint(user)}, "review_key": {key}})
			return f.id(`SELECT COALESCE(MAX(id),0) FROM rbac_access_reviews WHERE company_id=$1 AND subject_user_id=$2`, ours, user), page
		}
		decide := func(c *sweepClient, review int64, decision string) (int, string) {
			return c.tell(fmt.Sprintf("/access/reviews/%d", review), url.Values{"decision": {decision}})
		}
		review, page := open(both, "2026-Q4")
		require.Contains(t, page, "Review opened")
		require.Contains(t, page, f.email("both"))
		same, _ := open(both, "2026-Q4")
		require.Equal(t, review, same)
		code, _ := decide(f.signIn("other"), review, "end")
		require.Equal(t, http.StatusNotFound, code)
		_, page = decide(c, review, "whatever")
		require.Contains(t, page, "Check the form")
		_, page = decide(c, review, "keep")
		require.Contains(t, page, "Decision saved")
		require.Contains(t, f.rolesOf(both), "second")
		_, page = decide(c, review, "end")
		require.Contains(t, page, "has been decided")

		own, _ := open(boss, "2026-Q4")
		held := f.rolesOf(boss)
		_, page = decide(c, own, "keep")
		require.Contains(t, page, "changed by another administrator")
		require.Equal(t, http.StatusForbidden, c.sendJSON(http.MethodPost, fmt.Sprintf("/permissions/access-reviews/%d/decision", own), `{"decision":"REVOKE"}`).Code)
		require.Equal(t, held, f.rolesOf(boss))

		review, _ = open(both, "2027-Q1")
		_, page = decide(c, review, "end")
		require.Contains(t, page, "Decision saved")
		require.Equal(t, fmt.Sprintf("elsewhere-%[1]s | B:elsewhere-%[1]s", f.suffix), f.rolesOf(both), "what is held in another company stays")
		require.Equal(t, "COMPLETED REVOKE", f.text(`SELECT status||' '||decision FROM rbac_access_reviews WHERE id=$1`, review))
		require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, fmt.Sprintf("/access/users/%d", both), nil, nil).Code, "no longer works here")
	})
}

func TestTheRolePageChangesOnlyWhatItsUserHolds(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		ours, _, _ := f.company("A")
		f.company("B")
		f.user("boss", ours, administrator...)
		org := f.user("org", ours, append([]string{"org.edit"}, administrator...)...)
		role := f.role("team", "sales.customer.view", "finance.gl.edit")
		id := func(permission string) string {
			return fmt.Sprint(f.id(`SELECT id FROM permissions WHERE name=$1`, permission))
		}
		sales, ledger, assign, stock := id("sales.customer.view"), id("finance.gl.edit"), id("permissions.assign"), id("inventory.view")
		set := func(c *sweepClient, role int64, opened, granted []string) string {
			_, page := c.tell(fmt.Sprintf("/access/roles/%d", role), url.Values{"opened": opened, "granted": granted})
			return page
		}
		has := func(role int64) string {
			return f.text(`SELECT COALESCE(STRING_AGG(p.name,',' ORDER BY p.name),'') FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id WHERE rp.role_id=$1`, role)
		}
		boss, c := f.signIn("boss"), f.signIn("org")
		require.Contains(t, set(boss, role, []string{sales, ledger}, []string{ledger}), "only an administrator of the organization")
		require.Equal(t, "finance.gl.edit,sales.customer.view", has(role))

		require.Contains(t, set(c, role, []string{sales, ledger}, []string{sales}), "rights that you do not hold", "taking")
		require.Contains(t, set(c, role, []string{sales, ledger}, []string{sales, ledger, stock}), "rights that you do not hold", "giving")
		require.Equal(t, "finance.gl.edit,sales.customer.view", has(role))
		require.Contains(t, set(c, role, []string{sales, ledger}, []string{ledger, assign}), "Permissions of the role saved")
		require.Equal(t, "finance.gl.edit,permissions.assign", has(role))
		require.Contains(t, set(c, role, []string{ledger}, []string{ledger, assign}), "saved", "somebody else gave the same")
		require.Contains(t, set(c, role, []string{sales, ledger, assign}, []string{sales, ledger}), "saved")
		require.Equal(t, "finance.gl.edit", has(role), "only what the user changed is changed")
		require.Contains(t, set(c, role, []string{sales, ledger}, []string{ledger}), "saved", "it is gone already")
		page := c.do(http.MethodGet, fmt.Sprintf("/access/roles/%d", role), nil, nil).Body.String()
		require.Contains(t, page, `name="granted" value="`+sales+`" >`)
		require.Contains(t, page, `<input type="hidden" name="granted" value="`+ledger+`">`)

		own := f.id(`SELECT role_id FROM user_roles WHERE user_id=$1`, org)
		var all, less []string
		for _, name := range append([]string{"org.edit"}, administrator...) {
			if all = append(all, id(name)); name != "permissions.assign" {
				less = append(less, id(name))
			}
		}
		require.Contains(t, set(c, own, all, less), "You would lose access")
		require.Contains(t, has(own), "permissions.assign")
		require.Equal(t, "2", f.text(`SELECT COUNT(*)::text FROM audit_logs WHERE entity='role' AND entity_id=$1::text AND actor_id=$2`, fmt.Sprint(role), org))
	})
}

// TestRolesForATime begin and end by themselves, in both places where rights are
// read, and what the operator gave stays.
func TestRolesForATime(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	ctx := t.Context()
	ours, _, _ := f.company("A")
	theirs, _, _ := f.company("B")
	org := f.user("org", ours, append([]string{"org.edit"}, administrator...)...)
	worker := f.user("worker", ours)
	operator := f.role("Operator", "sales.customer.view")
	byHand := f.role("byhand")
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2),($1,$3)`, worker, byHand, operator)
	service := access.NewService(f.pool, []string{" operator-" + f.suffix + " "}, false)
	actor := access.Actor{UserID: org, CompanyID: ours, Companies: []int64{ours}, Organization: true}

	soon, later := time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
	role := f.role("temporary", "sales.customer.view")
	id, err := service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: role, From: &soon, Until: &later})
	require.NoError(t, err)
	require.NoError(t, service.SyncRoles(ctx))
	require.NotContains(t, f.rolesOf(worker), "temporary")
	f.exec(`UPDATE rbac_user_role_assignments SET created_at=NOW()-INTERVAL '2 hours',valid_from=NOW()-INTERVAL '1 hour' WHERE id=$1`, id)
	require.NoError(t, service.SyncRoles(ctx))
	require.Contains(t, f.rolesOf(worker), "temporary-"+f.suffix+",")
	f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW()-INTERVAL '1 minute' WHERE id=$1`, id)
	require.NoError(t, service.SyncRoles(ctx))
	require.NotContains(t, f.rolesOf(worker), "temporary")
	require.Contains(t, f.rolesOf(worker), "byhand", "a role that is held in no company is left alone")

	// What somebody took away by hand does not come back, not even with another role.
	f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=(SELECT id FROM roles WHERE name=$2)`, worker, "worker-"+f.suffix)
	other, err := service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: f.role("other")})
	require.NoError(t, err)
	require.NoError(t, service.SyncRoles(ctx))
	require.Contains(t, f.rolesOf(worker), "other-")
	require.NotContains(t, strings.Split(f.rolesOf(worker), " | ")[0], "worker-")
	require.NoError(t, service.EndRole(ctx, actor, other))

	// Ending a role that has not begun leaves nothing behind.
	id, err = service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: role, From: &soon})
	require.NoError(t, err)
	require.NoError(t, service.EndRole(ctx, actor, id))
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE id=$1`, id))

	// Roles that work in every company are the operator's.
	_, err = service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: operator})
	require.ErrorIs(t, err, access.ErrGlobalRole)
	require.ErrorIs(t, service.SetRole(ctx, actor, operator, nil, nil), access.ErrGlobalRole)
	review, err := service.OpenReview(ctx, actor, worker, "q")
	require.NoError(t, err)
	require.ErrorIs(t, service.DecideReview(ctx, actor, review, false), access.ErrGlobalRole)
	require.ErrorIs(t, service.SetActive(ctx, actor, worker, false), access.ErrMoreRights)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,valid_to) VALUES($1,$2,$3,'2020-01-01','2020-02-01')`, theirs, worker, operator)
	require.NoError(t, service.SyncRoles(ctx))
	require.Contains(t, f.rolesOf(worker), "Operator")

	// Somebody without a company can be brought into one, and so can whoever works
	// where the administrator does; others stay unknown.
	nobody := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','nobody') RETURNING id`, f.email("nobody"))
	_, err = service.GiveRole(ctx, actor, nobody, access.NewRole{RoleID: role})
	require.NoError(t, err)
	stranger := f.user("stranger", theirs)
	_, err = service.GiveRole(ctx, actor, stranger, access.NewRole{RoleID: role})
	require.ErrorIs(t, err, access.ErrNotFound)
	actor.Companies = append(actor.Companies, theirs)
	_, err = service.GiveRole(ctx, actor, stranger, access.NewRole{RoleID: role})
	require.NoError(t, err)
	actor.Organization = false
	_, err = service.Person(ctx, actor, f.user("another", theirs))
	require.ErrorIs(t, err, access.ErrNotFound)
}
