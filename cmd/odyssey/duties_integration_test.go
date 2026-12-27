//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestDutiesThatCheckEachOther meet in one person only with a reason, which somebody else gives.
func TestDutiesThatCheckEachOther(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		money := []string{"finance.payment.propose", "finance.payment.approve", "finance.payment.view"}
		boss := f.user("boss", company, append(slices.Clone(administrator), money...)...)
		f.user("second", company, "permissions.review", "users.view")
		f.user("assigner", company, "permissions.assign", "users.view")
		f.user("nobody", company, "users.view")
		stranger := f.user("stranger", other, append(slices.Clone(administrator), money...)...)
		ann, bob := f.user("ann", company), f.user("bob", company)
		proposer, approver, both := f.role("proposer", "finance.payment.propose"), f.role("approver", "finance.payment.approve"), f.role("both", money...)
		c := f.signIn("boss")
		give := func(user, role int64, reason string) string {
			t.Helper()
			c.quiet()
			_, said := c.tell(fmt.Sprintf("/access/users/%d/roles", user), url.Values{"role_id": {fmt.Sprint(role)}, "reason": {reason}})
			return said
		}
		reason := func(user int64) string {
			return f.text(`SELECT COALESCE((SELECT STRING_AGG(conflict||': '||reason||' ('||accepted_by||')','; ' ORDER BY conflict) FROM duty_exceptions WHERE user_id=$1 AND company_id=$2),'')`, user, company)
		}
		held := func(user int64) int64 {
			return f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2 AND (valid_to IS NULL OR valid_to>NOW())`, user, company)
		}

		// One role with both, or one role after the other.
		had := held(ann)
		require.Contains(t, give(ann, both, " "), "Proposes and approves payments")
		require.Equal(t, had, held(ann))
		require.Contains(t, give(ann, both, strings.Repeat("x", 501)), "Check the form")
		require.Equal(t, had, held(ann))
		require.Contains(t, give(ann, both, "Kantor kecil"), "Role given")
		require.Equal(t, fmt.Sprintf("pay-propose-approve: Kantor kecil (%d)", boss), reason(ann))
		require.Contains(t, give(bob, proposer, ""), "Role given")
		require.Contains(t, give(bob, approver, ""), "give a reason")
		require.Empty(t, reason(bob))

		// A role that changes makes it without anybody being asked: the page shows it, and somebody else decides.
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='finance.payment.approve'`, proposer)
		page := f.signIn("second").do(http.MethodGet, "/access/duties", nil, nil).Body.String()
		require.Contains(t, page, f.email("bob"))
		require.Contains(t, page, "Kantor kecil")
		require.Contains(t, page, fmt.Sprintf(`/access/roles/%d`, proposer))
		require.NotContains(t, page, f.email("stranger"))
		decide := func(client *sweepClient, user int64, decision, why string) (int, string) {
			client.quiet()
			conflicts := []string{"pay-propose-approve"}
			if decision == "accept" { // as the page names them
				conflicts = conflicts[:0]
				_, form, _ := strings.Cut(client.do(http.MethodGet, "/access/duties", nil, nil).Body.String(), fmt.Sprintf(`name="person" value="%d">`, user))
				form, _, _ = strings.Cut(form, "</form>")
				for _, seen := range regexp.MustCompile(`name="conflict" value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
					conflicts = append(conflicts, seen[1])
				}
			}
			return client.tell("/access/duties", url.Values{"person": {fmt.Sprint(user)}, "conflict": conflicts, "decision": {decision}, "reason": {why}})
		}
		second := f.signIn("second")
		_, said := decide(second, bob, "accept", "  ")
		require.Contains(t, said, "Check the form")
		_, said = decide(second, bob, "accept", "Sampai Maret")
		require.Contains(t, said, "Reason saved")
		require.Contains(t, reason(bob), "Sampai Maret")
		_, said = decide(c, boss, "accept", "mine")
		require.Contains(t, said, "changed by another administrator")
		require.Empty(t, reason(boss))
		_, said = decide(second, stranger, "accept", "not here")
		require.NotContains(t, said, "Reason saved")
		_, said = decide(second, bob, "accept", "it has one")
		require.NotContains(t, said, "Reason saved")
		require.Contains(t, reason(bob), "Sampai Maret")
		code, _ := decide(f.signIn("assigner"), bob, "reopen", "")
		require.Equal(t, http.StatusForbidden, code)
		require.Equal(t, http.StatusForbidden, f.signIn("nobody").do(http.MethodGet, "/access/duties", nil, nil).Code)
		_, said = decide(second, bob, "reopen", "")
		require.Contains(t, said, "Reason taken back")
		require.Empty(t, reason(bob))

		// A reason is about the roles that brought the pair then, not about any that bring it again, or for longer.
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW() WHERE user_id=$1 AND role_id=$2`, ann, both)
		require.Contains(t, give(ann, both, ""), "give a reason")
		require.Contains(t, give(ann, both, "Hari ini saja"), "Role given")
		require.Contains(t, reason(ann), "Hari ini saja")
		forGood := f.role("for-good", money...)
		require.Contains(t, give(ann, forGood, ""), "give a reason")
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW() WHERE user_id=$1 AND role_id=$2`, ann, both)
		require.Contains(t, give(ann, approver, ""), "Role given")
		open := func(user int64) bool {
			_, form, _ := strings.Cut(second.do(http.MethodGet, "/access/duties", nil, nil).Body.String(), fmt.Sprintf(`name="person" value="%d">`, user))
			form, _, _ = strings.Cut(form, "</form>")
			return strings.Contains(form, `value="accept"`)
		}
		require.False(t, open(ann))
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='finance.payment.propose'`, approver)
		require.True(t, open(ann), "the old reason was about another role")
		_, said = decide(second, ann, "accept", "Untuk peran ini")
		require.Contains(t, said, "Reason saved")
		require.False(t, open(ann))
		// Taken from the role and given back: another reason.
		propose := f.id(`SELECT id FROM permissions WHERE name='finance.payment.propose'`)
		right := func(opened, granted string) {
			t.Helper()
			_, said := f.signIn("owner").tell(fmt.Sprintf("/access/roles/%d", approver), url.Values{"opened": {opened}, "granted": {granted}})
			require.Contains(t, said, "Permissions of the role saved")
		}
		f.user("owner", company, append(slices.Clone(administrator), append(slices.Clone(money), "org.edit")...)...)
		right(fmt.Sprint(propose), "")
		right("", fmt.Sprint(propose))
		require.True(t, open(ann))

		// Two roles brought it, one is over, and the other learns to do both.
		dora := f.user("dora", company)
		first, last := f.role("first", "finance.payment.propose"), f.role("last", "finance.payment.approve")
		require.Contains(t, give(dora, first, ""), "Role given")
		require.Contains(t, give(dora, last, "Selama Budi sakit"), "Role given")
		require.False(t, open(dora))
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW() WHERE user_id=$1 AND role_id=$2`, dora, last)
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='finance.payment.approve'`, first)
		require.True(t, open(dora), "Budi is well again")

		// Entering an invoice and paying it, also without a batch.
		payer, clerk := f.role("payer", "finance.ap.payment"), f.role("clerk", "finance.ap.create", "finance.ap.post")
		f.user("all", company, append(slices.Clone(administrator), "finance.ap.payment", "finance.ap.create", "finance.ap.post")...)
		c = f.signIn("all")
		carl := f.user("carl", company)
		require.Contains(t, give(carl, payer, ""), "Role given")
		require.Contains(t, give(carl, clerk, ""), "releases their payment")
		c = f.signIn("boss")

		// The older address, and a new account.
		w := c.do(http.MethodPost, "/permissions/scoped-assignments", url.Values{"user_id": {fmt.Sprint(bob)}, "role_id": {fmt.Sprint(both)}}, nil)
		require.Equal(t, http.StatusConflict, w.Code, "%s", "the pair is there already, and gets another source")
		w = c.do(http.MethodPost, "/permissions/scoped-assignments", url.Values{"user_id": {fmt.Sprint(bob)}, "role_id": {fmt.Sprint(both)}, "reason": {"Lewat program"}}, nil)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		created := url.Values{"name": {"New"}, "email": {f.email("new")}, "password": {suitePassword}, "password_confirm": {suitePassword}, "role_id": {fmt.Sprint(both)}}
		w = c.do(http.MethodPost, "/users", created, nil)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code)
		require.Contains(t, w.Body.String(), "give a reason")
		require.Zero(t, f.id(`SELECT COUNT(*) FROM users WHERE email=$1`, f.email("new")))
		created.Set("reason", "Pengganti")
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/users", created, nil).Code)
		require.Contains(t, reason(f.id(`SELECT id FROM users WHERE email=$1`, f.email("new"))), "Pengganti")
		fresh := f.user("fresh", company)
		w = c.do(http.MethodPost, "/permissions/scoped-assignments", url.Values{"user_id": {fmt.Sprint(fresh)}, "role_id": {fmt.Sprint(both)}}, nil)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "give a reason")

		require.EqualValues(t, 7, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='duties.accepted' AND company_id=$1`, company))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='duties.reopened' AND company_id=$1`, company))
		require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/access/roles/%d", both), nil, nil).Body.String(), "combines duties")
	})
}

// TestRoleTemplates: a role is made from one with rights that its maker holds, and roles can be compared.
func TestRoleTemplates(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		cashier := access.Templates[slices.IndexFunc(access.Templates, func(r access.Template) bool { return r.Key == "cashier" })]
		buyer := access.Templates[slices.IndexFunc(access.Templates, func(r access.Template) bool { return r.Key == "buyer" })]
		rights := append(append(slices.Clone(administrator), cashier.Rights...), "roles.edit", "org.edit")
		f.user("boss", company, rights...)
		f.user("local", company, append(append(slices.Clone(administrator), cashier.Rights...), "roles.edit")...)
		f.user("reader", company, "roles.view")
		f.user("nobody", company, "users.view")
		c := f.signIn("boss")
		make := func(client *sweepClient, key, name string) (int, string) {
			client.quiet()
			return client.tell("/access/templates/"+key, url.Values{"name": {name}})
		}
		page := c.do(http.MethodGet, "/access/templates", nil, nil).Body.String()
		require.Contains(t, page, `action="/access/templates/cashier"`)
		require.NotContains(t, page, `action="/access/templates/buyer"`, "rights that the maker does not hold")
		name := "Kasir " + f.suffix
		_, said := make(c, "cashier", name)
		require.Contains(t, said, "Role created")
		role := f.id(`SELECT id FROM roles WHERE name=$1`, name)
		require.Equal(t, strings.Join(cashier.Rights, ","), f.text(`SELECT STRING_AGG(p.name,',' ORDER BY p.name) FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id WHERE rp.role_id=$1`, role))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM user_roles WHERE role_id=$1`, role))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='roles.created' AND entity_id=$1`, fmt.Sprint(role)))
		_, said = make(c, "cashier", " "+strings.ToUpper(name))
		require.Contains(t, said, "exists already")
		_, said = make(c, "cashier", "")
		require.Contains(t, said, "Check the form")
		_, said = make(c, "buyer", "Pembeli "+f.suffix)
		require.Contains(t, said, "rights that you do not hold")
		_, said = make(f.signIn("local"), "cashier", "Lain "+f.suffix)
		require.Contains(t, said, "only an administrator of the organization")
		code, _ := make(c, "nothing", "Lain "+f.suffix)
		require.Equal(t, http.StatusNotFound, code)
		reader := f.signIn("reader")
		code, _ = make(reader, "cashier", "Lain "+f.suffix)
		require.Equal(t, http.StatusForbidden, code)
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM roles WHERE name LIKE '%'||$1 AND description='Cashier'`, f.suffix))
		require.NotContains(t, reader.do(http.MethodGet, "/access/templates", nil, nil).Body.String(), "<form class=\"button-group\"")

		page = reader.do(http.MethodGet, fmt.Sprintf("/access/compare?one=r%d&other=buyer", role), nil, nil).Body.String()
		require.Contains(t, page, fmt.Sprintf("0 rights in common, %d different", len(buyer.Rights)+len(cashier.Rights)))
		require.Contains(t, page, "<code>procurement.edit</code>")
		page = reader.do(http.MethodGet, fmt.Sprintf("/access/compare?one=r%d&other=cashier", role), nil, nil).Body.String()
		require.Contains(t, page, "No differences")
		require.Equal(t, http.StatusOK, reader.do(http.MethodGet, "/access/compare?one=x&other='", nil, nil).Code)
		require.Equal(t, http.StatusForbidden, f.signIn("nobody").do(http.MethodGet, "/access/compare", nil, nil).Code)

		// Every right of every template is one of the database as well.
		for _, template := range access.Templates {
			require.EqualValues(t, len(template.Rights), f.id(`SELECT COUNT(*) FROM permissions WHERE name=ANY($1)`, template.Rights), template.Key)
		}
		require.NotEmpty(t, shared.AllPermissionNames())
	})
}

// TestReviewsOfEverybody: a company asks about all its people at once, and keeps what was decided about.
func TestReviewsOfEverybody(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		f.user("boss", company, administrator...)
		f.user("stranger", other, administrator...)
		ann, bob, gone := f.user("ann", company), f.user("bob", company), f.user("gone", company)
		f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, gone)
		clerk, payer := f.role("=clerk", "sales.customer.view"), f.role("payer", "finance.payment.propose", "finance.payment.approve")
		f.works(ann, company, clerk)
		f.works(bob, company, payer)
		c := f.signIn("boss")
		all := func() string {
			c.quiet()
			_, said := c.tell("/access/reviews", url.Values{"person": {"all"}, "review_key": {"2026-Q4"}})
			return said
		}
		require.Contains(t, all(), "3 reviews opened")
		require.Contains(t, all(), "0 reviews opened")
		require.Zero(t, f.id(`SELECT COUNT(*) FROM rbac_access_reviews WHERE company_id<>$1 AND review_key='2026-Q4' AND opened_by_user_id=(SELECT id FROM users WHERE email=$2)`, company, f.email("boss")))
		review := func(user int64) int64 {
			return f.id(`SELECT id FROM rbac_access_reviews WHERE company_id=$1 AND subject_user_id=$2`, company, user)
		}
		page := c.do(http.MethodGet, "/access/reviews", nil, nil).Body.String()
		require.Contains(t, page, "Proposes and approves payments")
		f.exec(`INSERT INTO duty_exceptions(company_id,user_id,conflict,reason,accepted_by,assignments) SELECT $1,$2,'pay-propose-approve','Kantor kecil',id,ARRAY(SELECT a.id FROM rbac_user_role_assignments a WHERE a.user_id=$2 AND a.company_id=$1 AND a.role_id=$4) FROM users WHERE email=$3`, company, bob, f.email("boss"), payer)
		decide := func(user int64, decision, seen string) string {
			_, said := c.tell(fmt.Sprintf("/access/reviews/%d", review(user)), url.Values{"decision": {decision}, "seen": {seen}})
			return said
		}
		// Nobody confirms a role that came after they opened the page.
		opened := c.seenReview(review(bob))
		more := f.role("more", "sales.order.view")
		f.works(bob, company, more)
		require.Contains(t, decide(bob, "keep", opened), "look again")
		opened = c.seenReview(review(bob))
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='finance.gl.edit'`, more)
		require.Contains(t, decide(bob, "keep", opened), "look again", "the same role, and it allows more")
		require.Contains(t, decide(bob, "keep", ""), "look again")
		require.Contains(t, decide(bob, "keep", c.seenReview(review(bob))), "Decision saved")
		require.Contains(t, decide(ann, "end", c.seenReview(review(ann))), "Decision saved")

		// Later changes do not change what was decided about.
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=clock_timestamp() WHERE user_id=$1`, bob)
		// Bob works for somebody else now, with another name, and an older review kept nothing but the decision.
		f.works(bob, other, clerk)
		f.exec(`UPDATE users SET email='elsewhere-'||email,name='Robert',mfa_enabled=TRUE WHERE id=$1`, bob)
		f.exec(`INSERT INTO sessions(id,user_id,expires_at) VALUES($1,$2,NOW()+INTERVAL '1 day')`, "later-"+f.suffix, bob)
		f.exec(`INSERT INTO rbac_access_reviews(company_id,subject_user_id,review_key,status,decision,opened_by_user_id,decided_by_user_id,decided_at) SELECT $1,$2,'2026-Q1','COMPLETED','APPROVE',id,id,NOW() FROM users WHERE email=$3`, company, bob, f.email("boss"))
		// So does somebody whose review is still open.
		cara := f.user("cara", company)
		require.Contains(t, all(), "1 reviews opened")
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=clock_timestamp() WHERE user_id=$1`, cara)
		f.works(cara, other, clerk)
		f.exec(`UPDATE users SET email='elsewhere-'||email,name='Carla' WHERE id=$1`, cara)
		f.exec(`INSERT INTO sessions(id,user_id,expires_at) VALUES($1,$2,NOW()+INTERVAL '1 day')`, "cara-"+f.suffix, cara)
		w := c.do(http.MethodGet, "/access/reviews/export?name=2026-Q4", nil, nil)
		require.Contains(t, w.Body.String(), fmt.Sprintf("2026-Q4,user %d,,no,no,,,,open,,", cara))
		require.Equal(t, "text/csv; charset=utf-8", w.Header().Get("Content-Type"))
		lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
		require.Len(t, lines, 5)
		line := func(name string) string {
			return lines[slices.IndexFunc(lines, func(l string) bool {
				return strings.Contains(l, f.email(name)+",") && strings.HasPrefix(l, "2026-Q4,"+f.email(name))
			})]
		}
		require.Contains(t, line("ann"), `,"'=clerk-`, "no formula of a spreadsheet")
		require.Contains(t, line("ann"), ",decided,ended,"+f.email("boss"))
		require.Contains(t, line("bob"), "payer-")
		require.Contains(t, line("bob"), "Proposes and approves payments ("+f.email("boss")+": Kantor kecil)")
		require.Contains(t, line("bob"), ",decided,kept,"+f.email("boss")+",")
		require.Contains(t, line("bob"), ","+f.email("boss")+",20")
		require.Contains(t, line("bob"), ",yes,no,,", "no second step, and no sign-in, at that time")
		everything := c.do(http.MethodGet, "/access/reviews/export", nil, nil).Body.String()
		require.Contains(t, everything, fmt.Sprintf("2026-Q1,user %d,,no,no,,", bob))
		require.NotContains(t, everything+c.do(http.MethodGet, "/access/reviews", nil, nil).Body.String(), "elsewhere-")
		require.Contains(t, line("boss"), ",open,,")
		require.NotContains(t, w.Body.String(), f.email("stranger"))
		require.Len(t, strings.Split(strings.TrimSpace(c.do(http.MethodGet, "/access/reviews/export?name=none", nil, nil).Body.String()), "\n"), 1)
		require.NotContains(t, f.signIn("stranger").do(http.MethodGet, "/access/reviews/export", nil, nil).Body.String(), "2026-Q4")
		f.user("reader", company, "users.view")
		require.Equal(t, http.StatusForbidden, f.signIn("reader").do(http.MethodGet, "/access/reviews/export", nil, nil).Code)
	})
}

// TestDutiesMigration goes down and up again.
func TestDutiesMigration(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000263_duties." + step + ".sql")
		require.NoError(t, err)
		f.exec(string(migration))
	}
}
