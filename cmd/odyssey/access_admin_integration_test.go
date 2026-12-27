//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/hr/employees"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// tell posts a form and returns the status, and the page it leads to with the
// message on it.
func (c *sweepClient) tell(path string, form url.Values) (int, string) {
	w := c.do(http.MethodPost, path, form, nil)
	if to, _, _ := strings.Cut(w.Header().Get("Location"), "#"); w.Code == http.StatusSeeOther { // as a browser does
		return w.Code, c.do(http.MethodGet, to, nil, http.Header{"Accept": {"text/html"}}).Body.String()
	}
	return w.Code, w.Body.String()
}

// seenReview is what the page says about the roles in an open review, or something else if it is not there.
func (c *sweepClient) seenReview(review int64) string {
	page := c.do(http.MethodGet, "/access/reviews", nil, nil).Body.String()
	seen := regexp.MustCompile(fmt.Sprintf(`action="/access/reviews/%d">\s*<input[^>]*><input type="hidden" name="seen" value="([^"]*)"`, review)).FindStringSubmatch(page)
	if seen == nil {
		return "nothing"
	}
	return seen[1]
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
	f.exec(`INSERT INTO user_roles(user_id,role_id,from_company) VALUES($1,$2,TRUE) ON CONFLICT DO NOTHING`, user, role)
}

var administrator = []string{"users.view", "users.edit", "permissions.assign", "permissions.review", "roles.view", "sales.customer.view"}

func (f *httpSuite) rolesOf(user int64) string {
	return f.text(`SELECT COALESCE((SELECT STRING_AGG(r.name,',' ORDER BY r.name) FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=$1),'')||' | '||
		COALESCE((SELECT STRING_AGG(c.name||':'||r.name,',' ORDER BY c.name,r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id JOIN companies c ON c.id=a.company_id
			WHERE a.user_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())),'')`, user)
}

func onBothProfiles(t *testing.T, test func(t *testing.T, f *httpSuite, inCompany bool)) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) { test(t, newHTTPSuiteFor(t, profile), app.ScopesPermissions(profile)) })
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
		require.Equal(t, http.StatusBadRequest, c.sendJSON(http.MethodPost, "/permissions/scoped-assignments", fmt.Sprintf(`{"user_id":%d,"role_id":%d,"branch_id":1}`, worker, f.role("branch"))).Code)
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

		// Somebody who works in two companies: both read what happened to the account.
		f.works(f.id(`SELECT id FROM users WHERE email=$1`, f.email("boss")), theirs, f.id(`SELECT role_id FROM rbac_user_role_assignments WHERE user_id=(SELECT id FROM users WHERE email=$1) LIMIT 1`, f.email("boss")))
		account(c, both, "close")
		require.Equal(t, fmt.Sprintf("%d,%d", min(ours, theirs), max(ours, theirs)), f.text(`SELECT COALESCE(STRING_AGG(company_id::text,',' ORDER BY company_id),'') FROM audit_logs WHERE action='users.closed' AND entity_id=$1`, fmt.Sprint(both)))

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
		second := f.role("second", "users.view")
		f.works(both, ours, second)
		f.works(boss, ours, f.role("spare"))
		c := f.signIn("boss")
		open := func(user int64, key string) (int64, string) {
			_, page := c.tell("/access/reviews", url.Values{"person": {fmt.Sprint(user)}, "review_key": {key}})
			return f.id(`SELECT COALESCE(MAX(id),0) FROM rbac_access_reviews WHERE company_id=$1 AND subject_user_id=$2`, ours, user), page
		}
		decide := func(c *sweepClient, review int64, decision string) (int, string) {
			return c.tell(fmt.Sprintf("/access/reviews/%d", review), url.Values{"decision": {decision}, "seen": {c.seenReview(review)}})
		}
		review, page := open(both, "2026-Q4")
		require.Contains(t, page, "Review opened")
		require.Contains(t, page, f.email("both"))
		same, _ := open(both, "2026-Q4")
		require.Equal(t, review, same)
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='access_review.opened' AND entity_id=$1::text`, fmt.Sprint(review)))
		code, _ := decide(f.signIn("other"), review, "end")
		require.Equal(t, http.StatusNotFound, code)
		_, page = decide(c, review, "whatever")
		require.Contains(t, page, "Check the form")
		_, page = decide(c, review, "keep")
		require.Contains(t, page, "Decision saved")
		require.Contains(t, f.rolesOf(both), "second")
		_, page = decide(c, review, "end")
		require.Contains(t, page, "has been decided")
		_, page = open(both, "2026-Q4")
		require.Contains(t, page, "choose another name")

		// Ending takes the rights that ending each role takes.
		chief := f.user("chief", ours, "finance.gl.edit")
		above, _ := open(chief, "2026-Q4")
		_, page = decide(c, above, "end")
		require.Contains(t, page, "rights that you do not hold")
		require.Contains(t, f.rolesOf(chief), "A:chief")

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
		require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, fmt.Sprintf("/access/users/%d", both), nil, nil).Code, "only works elsewhere now")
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
// read, and what the operator gave or took by hand stays so.
func TestRolesForATime(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	ctx := t.Context()
	ours, _, _ := f.company("A")
	org := f.user("org", ours, append([]string{"org.edit"}, administrator...)...)
	worker := f.user("worker", ours)
	operator := f.role("Operator", "sales.customer.view")
	byHand, both := f.role("byhand"), f.role("both")
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2),($1,$3),($1,$4)`, worker, byHand, operator, both)
	service := access.NewService(f.pool, []string{" operator-" + f.suffix + " "}, false)
	actor := access.Actor{UserID: org, CompanyID: ours, Companies: []int64{ours}, Organization: true}
	global := func() string { return strings.Split(f.rolesOf(worker), " | ")[0] }
	give := func(role int64, from, until *time.Time) int64 {
		id, err := service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: role, From: from, Until: until})
		require.NoError(t, err)
		return id
	}
	sync := func() { require.NoError(t, service.SyncRoles(ctx)) }
	before := func(id int64, column string) {
		f.exec(`UPDATE rbac_user_role_assignments SET `+column+`=NOW()-INTERVAL '1 minute' WHERE id=$1`, id)
	}

	soon, later := time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
	role := f.role("temporary", "sales.customer.view")
	id := give(role, &soon, &later)
	sync()
	require.NotContains(t, global(), "temporary")
	before(id, "valid_from")
	sync()
	require.Contains(t, global(), "temporary")
	f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=$2`, worker, role)
	sync()
	require.NotContains(t, global(), "temporary", "taken away by hand")
	f.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '1 hour' WHERE id=$1`, id)
	before(id, "valid_to")
	id = give(role, nil, nil)
	require.Contains(t, global(), "temporary")
	f.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '1 hour' WHERE id=$1`, id)
	before(id, "valid_to")
	sync()
	require.NotContains(t, global(), "temporary", "its time is over")

	// A role that the operator gave as well stays whatever happens to the other.
	id = give(both, &soon, nil)
	sync()
	require.Contains(t, global(), "both")
	require.NoError(t, service.EndRole(ctx, actor, id))
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE id=$1`, id), "one that has not begun leaves nothing behind")
	require.NoError(t, service.EndRole(ctx, actor, give(both, nil, nil)))
	require.Contains(t, global(), "both")
	require.Contains(t, global(), "byhand")
	person, err := service.Person(ctx, actor, worker)
	require.NoError(t, err)
	require.Contains(t, person.Operator, "both")

	// Roles that work in every company are the operator's, also those that an earlier
	// migration had given in companies.
	f.exec(`UPDATE user_roles SET from_company=TRUE WHERE user_id=$1 AND role_id=$2`, worker, operator)
	sync()
	require.Contains(t, global(), "Operator")
	_, err = service.GiveRole(ctx, actor, worker, access.NewRole{RoleID: operator})
	require.ErrorIs(t, err, access.ErrGlobalRole)
	require.ErrorIs(t, service.SetRole(ctx, actor, operator, nil, nil), access.ErrGlobalRole)
	require.ErrorIs(t, service.SetActive(ctx, actor, worker, false), access.ErrMoreRights)
}

// TestWhoeverBelongsElsewhereIsNotTakenOver: having had a role, a portal or an
// employment in another company keeps an account out of reach.
func TestWhoeverBelongsElsewhereIsNotTakenOver(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		ctx := t.Context()
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		org := f.user("org", ours, append([]string{"org.edit"}, administrator...)...)
		service := access.NewService(f.pool, nil, inCompany)
		actor := access.Actor{UserID: org, CompanyID: ours, Companies: []int64{ours}, Organization: true}
		sees := func(who access.Actor, user int64) bool {
			_, err := service.Person(ctx, who, user)
			if err != nil {
				require.ErrorIs(t, err, access.ErrNotFound)
			}
			people, err := service.People(ctx, who)
			require.NoError(t, err)
			listed := slices.ContainsFunc(people, func(e access.Entry) bool { return e.ID == user })
			_, err = service.Person(ctx, who, user)
			require.Equal(t, err == nil, listed, "the list and the page agree")
			return listed
		}
		plain := actor
		plain.Organization = false

		nobody := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','nobody') RETURNING id`, f.email("nobody"))
		require.True(t, sees(actor, nobody), "belongs to no company yet")
		require.False(t, sees(plain, nobody))

		employee := func(user, company int64, name string) {
			f.exec(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date) VALUES($1,$2,$3,$3,$3,'2020-01-01')`, company, user, name+f.suffix)
		}
		former := f.user("former", theirs)
		f.exec(`UPDATE rbac_user_role_assignments SET valid_from='2020-01-01',valid_to='2020-02-01' WHERE user_id=$1`, former)
		require.False(t, sees(actor, former), "worked in the other company")
		clerk := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','clerk') RETURNING id`, f.email("clerk"))
		employee(clerk, theirs, "E1")
		require.False(t, sees(actor, clerk), "employed in the other company")
		both := f.user("both", ours)
		employee(both, theirs, "E2")
		require.True(t, sees(actor, both))
		_, err := service.ResetPassword(ctx, actor, both)
		require.ErrorIs(t, err, access.ErrOtherCompany)
		require.ErrorIs(t, service.Rename(ctx, actor, both, "x", "x@example.com"), access.ErrOtherCompany)
		require.ErrorIs(t, service.SetActive(ctx, actor, both, false), access.ErrOtherCompany)

		// Somebody of this company alone is found again after their last role.
		own := f.user("own", ours)
		f.exec(`UPDATE rbac_user_role_assignments SET valid_from='2020-01-01',valid_to='2020-02-01' WHERE user_id=$1`, own)
		require.True(t, sees(plain, own))
		_, err = service.GiveRole(ctx, plain, own, access.NewRole{RoleID: f.role("again")})
		require.NoError(t, err)

		// To work in the other company is not to administer people there.
		viewer := f.role("viewer")
		f.works(org, theirs, viewer)
		actor.Companies = []int64{ours, theirs}
		_, err = service.ResetPassword(ctx, actor, both)
		if inCompany {
			require.ErrorIs(t, err, access.ErrOtherCompany)
			f.works(org, theirs, f.role("people", "users.edit", "permissions.assign"))
			_, err = service.ResetPassword(ctx, actor, both)
		}
		require.NoError(t, err)
		require.True(t, sees(actor, former), "administrators of both companies can bring people back")

		// Bringing somebody in brings their rights along where these count everywhere.
		cfo := f.user("cfo", theirs, "finance.gl.edit")
		_, err = service.GiveRole(ctx, actor, cfo, access.NewRole{RoleID: viewer})
		if inCompany {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, access.ErrMoreRights)
		}

		// A role is changed only by who administers wherever somebody holds it.
		sales := f.id(`SELECT id FROM permissions WHERE name='sales.customer.view'`)
		third, _, _ := f.company("C")
		common := f.role("common")
		require.NoError(t, service.SetRole(ctx, actor, common, nil, []int64{sales}))
		f.works(f.user("far", third), third, common)
		require.ErrorIs(t, service.SetRole(ctx, actor, common, []int64{sales}, nil), access.ErrOtherCompany)
		if inCompany {
			// Held by the actor in the other company, without the right in question there.
			mine := f.role("mine")
			f.works(org, theirs, mine)
			require.ErrorIs(t, service.SetRole(ctx, actor, mine, nil, []int64{sales}), access.ErrMoreRights)
			require.Equal(t, "", f.text(`SELECT COALESCE((SELECT 'given' FROM role_permissions WHERE role_id=$1),'')`, mine))
		}
	})
}

// TestARoleThatBeginsLaterCountsAtOnce, before somebody takes the account over.
func TestARoleThatBeginsLaterCountsAtOnce(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		ctx := t.Context()
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		boss := f.user("boss", ours, administrator...)
		service := access.NewService(f.pool, nil, inCompany)
		actor := access.Actor{UserID: boss, CompanyID: ours, Companies: []int64{ours, theirs}, Organization: true}
		soon := f.user("soon", ours)
		ledger := f.role("ledger", "finance.gl.edit")
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,pending) VALUES($1,$2,$3,NOW()+INTERVAL '1 day',TRUE)`, ours, soon, ledger)
		_, err := service.ResetPassword(ctx, actor, soon)
		require.ErrorIs(t, err, access.ErrMoreRights)

		// What every profile reads for the installation is compared there, too.
		f.works(boss, ours, f.role("operations", "system.operations.view"))
		f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=(SELECT id FROM roles WHERE name=$2)`, boss, "operations-"+f.suffix)
		_, err = service.GiveRole(ctx, actor, f.user("peer", ours), access.NewRole{RoleID: f.role("watch", "system.operations.view")})
		require.ErrorIs(t, err, access.ErrMoreRights)
		rights, err := service.Rights(ctx, actor)
		require.NoError(t, err)
		require.NotContains(t, rights, "system.operations.view")

		// A role that somebody elsewhere has only from the operator.
		far := f.user("far", theirs)
		hidden := f.role("hidden")
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, far, hidden)
		sales := f.id(`SELECT id FROM permissions WHERE name='sales.customer.view'`)
		actor.Companies = []int64{ours}
		err = service.SetRole(ctx, actor, hidden, nil, []int64{sales})
		require.ErrorIs(t, err, access.ErrOtherCompany)
		// Somebody who has it from an administrator here, and works there as something
		// else, only keeps it from being changed where roles are read together.
		shared1 := f.role("shared1")
		between := f.user("between", ours)
		f.works(between, ours, shared1)
		f.works(between, theirs, f.role("other1"))
		err = service.SetRole(ctx, actor, shared1, nil, []int64{sales})
		if inCompany {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, access.ErrOtherCompany)
		}

		// The page does not tell of roles held in another company.
		both := f.user("both", ours)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, theirs, both, hidden)
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, both, hidden)
		page, err := service.Person(ctx, actor, both)
		require.NoError(t, err)
		require.Empty(t, page.Operator)
	})
}

// TestNewAccountsFollowTheRulesAtTheirMoment: whoever lost their role while the form
// was on its way creates nobody.
func TestNewAccountsFollowTheRulesAtTheirMoment(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		boss := f.user("boss", company, administrator...)
		spare := f.role("spare")
		c := f.signIn("boss")
		create := func(name string) int {
			return c.do(http.MethodPost, "/users", url.Values{"name": {name}, "email": {f.email(name)}, "password": {"first-password-1"}, "password_confirm": {"first-password-1"}, "role_id": {fmt.Sprint(spare)}}, nil).Code
		}
		require.Equal(t, http.StatusSeeOther, create("before"))
		tx, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtext('access'))`)
		require.NoError(t, err)
		answer := make(chan int, 1)
		go func() { answer <- create("meanwhile") }()
		require.Eventually(t, func() bool {
			return f.id(`SELECT COUNT(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE l.locktype='advisory' AND NOT l.granted AND a.datname=current_database()`) > 0
		}, 10*time.Second, 20*time.Millisecond, "the creation waits")
		_, err = tx.Exec(t.Context(), `UPDATE rbac_user_role_assignments SET valid_from='2020-01-01',valid_to='2020-02-01' WHERE user_id=$1`, boss)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(t.Context()))
		require.Equal(t, http.StatusForbidden, <-answer)
		require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM users WHERE email=$1`, f.email("meanwhile")))
	})
}

// TestLeavingACompany ends what is held there, and the account only with the last one.
func TestLeavingACompany(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		ctx := t.Context()
		ours, _, _ := f.company("A")
		theirs, _, _ := f.company("B")
		hr := f.user("hr", ours, shared.PermHRChecklistAdmin)
		elsewhere := f.role("elsewhere")
		service := access.NewService(f.pool, []string{"operator-" + f.suffix}, inCompany)
		leave := func(user, actor int64) (left access.Departure, err error) {
			err = pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
				left, err = service.Leave(ctx, tx, ours, user, actor)
				return err
			})
			return left, err
		}
		active := func(user int64) bool {
			return f.text(`SELECT is_active::text FROM users WHERE id=$1`, user) == "true"
		}
		chief := f.user("chief", ours, administrator...)
		both := f.user("both", ours)
		f.works(both, theirs, elsewhere)
		left, err := leave(both, hr)
		require.NoError(t, err)
		require.Equal(t, access.Departure{Ended: []string{}, Remaining: []string{}}, left)
		require.Equal(t, fmt.Sprintf("elsewhere-%[1]s | B:elsewhere-%[1]s", f.suffix), f.rolesOf(both))
		require.True(t, active(both))
		left, err = leave(chief, hr)
		require.NoError(t, err)
		require.True(t, left.Closed)
		require.Equal(t, " | ", f.rolesOf(chief))
		require.Equal(t, "false 1", f.text(`SELECT is_active||' '||session_epoch FROM users WHERE id=$1`, chief))

		// What is over elsewhere does not keep an account open.
		former := f.user("former", ours)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,valid_to) VALUES($1,$2,$3,'1970-01-01',NOW()-INTERVAL '1 day')`, theirs, former, elsewhere)
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id,active) SELECT company_id,$1,'CUSTOMER',id,FALSE FROM customers WHERE company_id=$2 LIMIT 1`, former, theirs)
		f.exec(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date,status) VALUES($1,$2,'E1','E','e@example.test','2024-01-01','INACTIVE')`, theirs, former)
		left, err = leave(former, hr)
		require.NoError(t, err)
		require.True(t, left.Closed)
		// What begins there later does.
		soon := f.user("soon", ours)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,pending) VALUES($1,$2,$3,NOW()+INTERVAL '1 day',TRUE)`, theirs, soon, elsewhere)
		left, err = leave(soon, hr)
		require.NoError(t, err)
		require.False(t, left.Closed)

		// The operator writes roles without the mark. One held here ends, another is named.
		technician := f.user("technician", ours)
		f.works(technician, theirs, elsewhere)
		here, apart := f.role("servers", "system.operations.view"), f.role("apart", "roles.view")
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, ours, technician, here)
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2),($1,$3)`, technician, here, apart)
		left, err = leave(technician, hr)
		require.NoError(t, err)
		require.Equal(t, access.Departure{Ended: []string{"servers-" + f.suffix}, Remaining: []string{"apart-" + f.suffix}}, left)
		require.NotContains(t, f.rolesOf(technician), "servers-")
		// One that is held or planned elsewhere stays, and one that was held there once is
		// not named: HR here knows nothing of it.
		engineer := f.user("engineer", ours)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from) VALUES($1,$2,$3,NOW()+INTERVAL '1 day'),($4,$2,$3,NOW())`, theirs, engineer, here, ours)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,valid_to) VALUES($1,$2,$3,'1970-01-01',NOW()-INTERVAL '1 day')`, theirs, engineer, apart)
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2),($1,$3)`, engineer, here, apart)
		left, err = leave(engineer, hr)
		require.NoError(t, err)
		require.Equal(t, access.Departure{Ended: []string{}, Remaining: []string{}}, left)
		require.Contains(t, f.rolesOf(engineer), "servers-")

		// A role for one branch counts for the company where profiles know no branches.
		branchHR := f.user("branchhr", ours)
		f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1`, branchHR)
		people := f.role("people", shared.PermHRChecklistAdmin)
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) VALUES($1,$2,$3,$4)`, ours, branchHR, people, f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'B') RETURNING id`, ours, "BR"+f.suffix))
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, branchHR, people)
		_, err = leave(f.user("next", ours), branchHR)
		if inCompany {
			require.ErrorIs(t, err, access.ErrNoLonger)
		} else {
			require.NoError(t, err)
		}

		_, err = leave(hr, hr)
		require.ErrorIs(t, err, access.ErrOwn)
		_, err = leave(both, f.user("clerk", ours))
		require.ErrorIs(t, err, access.ErrNoLonger)
		operator := f.user("super", ours)
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, operator, f.role("operator"))
		_, err = leave(operator, hr)
		require.ErrorIs(t, err, access.ErrGlobalRole)

		// Two at once: one of them stays.
		for i := range 8 {
			pair := [2]int64{f.user(fmt.Sprint("one", i), ours, shared.PermHRChecklistAdmin), f.user(fmt.Sprint("two", i), ours, shared.PermHRChecklistAdmin)}
			var wg sync.WaitGroup
			for k := range pair {
				wg.Go(func() { _, err := leave(pair[1-k], pair[k]); assertRefusal(t, err) })
			}
			wg.Wait()
			require.NotEqual(t, active(pair[0]), active(pair[1]))
		}

		// Somebody accepts the invitation of another company meanwhile.
		guest := f.user("guest", ours)
		tx, err := f.pool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR NO KEY UPDATE`, guest)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) SELECT company_id,$1,'CUSTOMER',id FROM customers WHERE company_id=$2 LIMIT 1`, guest, theirs)
		require.NoError(t, err)
		done := make(chan access.Departure)
		go func() {
			left, err := leave(guest, hr)
			assertRefusal(t, err)
			done <- left
		}()
		f.waitForLock()
		require.NoError(t, tx.Commit(ctx))
		require.False(t, (<-done).Closed)
	})
}

// TestOffboardingSaysWhatBecameOfTheLogin: HR learns whether somebody who has left can
// still sign in, and a waiting change is told as such.
func TestOffboardingSaysWhatBecameOfTheLogin(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("hr", company, append([]string{shared.PermHRChecklistAdmin, "hr.employee.view"}, administrator...)...)
	there := f.role("there")
	c := f.signIn("hr")
	offboard := func(name string, more func(user int64)) string {
		user := f.user(name, company)
		more(user)
		employee := f.id(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date,status) VALUES($1,$2,$3,'E','e@example.test','2024-01-01','ACTIVE') RETURNING id`, company, user, name)
		template := f.id(`INSERT INTO hr_checklist_templates(company_id,code,name,kind) VALUES($1,$2,'Off','OFFBOARDING') RETURNING id`, company, name)
		list := f.id(`INSERT INTO hr_employee_checklists(company_id,employee_id,template_id,kind,termination_date,termination_reason) VALUES($1,$2,$3,'OFFBOARDING',CURRENT_DATE,'x') RETURNING id`, company, employee, template)
		_, page := c.tell(fmt.Sprintf("/hr/checklists/%d/complete", list), nil)
		return page
	}
	require.Contains(t, offboard("only", func(int64) {}), "the linked login has been deactivated")
	require.Contains(t, offboard("both", func(user int64) { f.works(user, other, there) }), "stays open for another company")
	require.Contains(t, offboard("ops", func(user int64) {
		f.works(user, other, there)
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, f.role("servers"))
	}), "Only the operator of the server ends: servers-")

	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtext('access'))`)
	require.NoError(t, err)
	res := c.do(http.MethodPost, "/users", url.Values{"name": {"Fresh"}, "email": {f.email("fresh")}, "password": {"first-password-1"}, "password_confirm": {"first-password-1"}, "role_id": {fmt.Sprint(there)}}, nil)
	require.Equal(t, http.StatusConflict, res.Code)
	require.Contains(t, res.Body.String(), "try again shortly")
}

// TestChangesOfAccessWaitForEachOther: two administrators cannot leave a company
// without one, and nothing that is given is lost.
func TestChangesOfAccessWaitForEachOther(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, inCompany bool) {
		ctx := context.Background()
		service := access.NewService(f.pool, nil, inCompany)
		boss := f.role("boss", administrator...)
		small, other := f.role("small", "sales.customer.view"), f.role("other", "sales.customer.view")
		for i := range 12 {
			company, _, _ := f.company(fmt.Sprint("R", i))
			first, second := f.user(fmt.Sprint("first", i), company), f.user(fmt.Sprint("second", i), company)
			f.works(first, company, boss)
			f.works(second, company, boss)
			held := func(user, role int64) int64 {
				return f.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2 AND company_id=$3`, user, role, company)
			}
			a, b := held(first, boss), held(second, boss)
			worker := f.user(fmt.Sprint("worker", i), company)
			as := func(user int64) access.Actor {
				return access.Actor{UserID: user, CompanyID: company, Companies: []int64{company}}
			}
			ending, err := service.GiveRole(ctx, as(first), worker, access.NewRole{RoleID: small})
			require.NoError(t, err)
			review, err := service.OpenReview(ctx, as(first), second, "q")
			require.NoError(t, err)

			var wg sync.WaitGroup
			wg.Go(func() { assertRefusal(t, service.EndRole(ctx, as(first), ending)) })
			wg.Go(func() {
				if _, err := service.GiveRole(ctx, as(first), worker, access.NewRole{RoleID: other}); err != nil {
					assertRefusal(t, err)
				}
			})
			wg.Go(func() { assertRefusal(t, service.SyncRoles(ctx)) })
			wg.Go(func() { _, err := service.OpenReview(ctx, as(first), worker, "q"); assertRefusal(t, err) })
			wg.Wait()
			require.Contains(t, strings.Split(f.rolesOf(worker), " | ")[0], "other-", "given while another role ended")
			require.NotContains(t, strings.Split(f.rolesOf(worker), " | ")[0], "small-")

			wg.Go(func() { assertRefusal(t, service.EndRole(ctx, as(second), a)) })
			wg.Go(func() { assertRefusal(t, service.EndRole(ctx, as(first), b)) })
			wg.Go(func() { assertRefusal(t, service.DecideReview(ctx, as(first), review, false, "")) })
			wg.Wait()
			require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE company_id=$1 AND role_id=$2 AND (valid_to IS NULL OR valid_to>NOW())`, company, boss), "one administrator is left")
		}
	})
}

// assertRefusal accepts success and the reasons a change may be refused for after it
// has waited, and nothing else.
func assertRefusal(t *testing.T, err error) {
	t.Helper()
	for _, reason := range []error{nil, access.ErrNoLonger, access.ErrMoreRights, access.ErrNotFound, access.ErrReviewClosed} {
		if errors.Is(err, reason) {
			return
		}
	}
	t.Errorf("failed instead of being refused: %v", err)
}

// TestTheLinkedAccountStays: saving an employee does not drop their account, and
// nobody links one of another company.
func TestTheLinkedAccountStays(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.exec(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date) VALUES($1,$2,$3,'Portal',$3,'2020-01-01')`, company, f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'x','portal') RETURNING id`, f.email("portal")), "E"+f.suffix)
	employee := f.id(`SELECT id FROM hr_employees WHERE employee_number=$1`, "E"+f.suffix)
	linked := f.id(`SELECT user_id FROM hr_employees WHERE id=$1`, employee)
	stranger := f.user("stranger", other)
	service := employees.NewService(f.pool, shared.NewAuditLogger(f.pool))
	offered := func(own *int64) []int64 {
		users, err := service.ListAvailableUsers(t.Context(), company, own)
		require.NoError(t, err)
		ids := []int64{}
		for _, u := range users {
			ids = append(ids, u.ID)
		}
		return ids
	}
	require.Equal(t, []int64{linked}, offered(nil))
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, linked)
	require.Empty(t, offered(nil), "a closed account is not offered to others")
	require.Equal(t, []int64{linked}, offered(&linked), "and stays with its employee")
	change := employees.UpdateInput{UserID: &stranger, EmployeeNumber: "E" + f.suffix, Name: "Portal", Email: "p@example.com", HireDate: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), ActorID: linked}
	_, err := service.Update(t.Context(), company, employee, change)
	require.ErrorIs(t, err, employees.ErrAccountElsewhere)
	change.UserID = &linked
	_, err = service.Update(t.Context(), company, employee, change)
	require.NoError(t, err)
	require.Equal(t, linked, f.id(`SELECT user_id FROM hr_employees WHERE id=$1`, employee))
}

// TestARoleOfEveryCompanyCountsInEach: the operator names it, and its holders do in every company what it allows, also in
// one that is new. When the operator takes it away, from the person or from the list, nothing of it stays.
func TestARoleOfEveryCompanyCountsInEach(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		ours, _, _ := f.company("A")
		ann := f.user("ann", ours)
		role := f.role("everywhere", "sales.customer.view")
		f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, ann, role)
		held := func(company int64) string {
			return f.text(`SELECT COUNT(*)||' '||COUNT(*) FILTER (WHERE from_global) FROM rbac_user_role_assignments WHERE user_id=$1 AND role_id=$2 AND company_id=$3`, ann, role, company)
		}
		sync := func(names ...string) {
			require.NoError(t, access.NewService(f.pool, names, true).SyncRoles(t.Context()))
		}
		name := " EVERYwhere-" + f.suffix
		sync()
		require.Equal(t, "0 0", held(ours))
		require.Equal(t, http.StatusForbidden, f.signIn("ann").do(http.MethodGet, "/sales/customers", nil, nil).Code, "a role that is held in no company")
		sync(name)
		sync(name)
		require.Equal(t, "1 1", held(ours))
		require.Equal(t, http.StatusOK, f.signIn("ann").do(http.MethodGet, "/sales/customers", nil, nil).Code)
		later, _, _ := f.company("B")
		sync(name)
		require.Equal(t, "1 1", held(later), "also in a company that is new")

		// What somebody was given in one company is not the operator's.
		given, _, _ := f.company("C")
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, given, ann, role)
		sync(name)
		require.Equal(t, "1 0", held(given))
		sync("another")
		require.Equal(t, "0 0 1 0", held(ours)+" "+held(given), "no longer on the list")
		sync(name)
		require.Equal(t, "1 1", held(ours))

		// Whoever makes a company holds the same roles in it, and this one is still the operator's.
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name IN ('org.view','org.edit','master.view','master.edit')`, role)
		form := url.Values{"code": {"N" + f.suffix}, "name": {"New"}, "address": {"x"}}
		require.Equal(t, http.StatusSeeOther, f.signIn("ann").do(http.MethodPost, "/masterdata/companies", form, nil).Code)
		made := f.id(`SELECT id FROM companies WHERE code=$1`, "N"+f.suffix)
		require.Equal(t, "1 1", held(made))
		f.exec(`DELETE FROM user_roles WHERE user_id=$1 AND role_id=$2`, ann, role)
		sync(name)
		require.Equal(t, "0 0", held(made))
		require.Equal(t, "0 0 1 0", held(ours)+" "+held(given), "taken from the person")
		require.Zero(t, f.id(`SELECT COUNT(*) FROM user_roles WHERE user_id=$1 AND role_id=$2`, ann, role), "and it does not come back")
	})
}
