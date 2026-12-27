//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// reviews are the documents of a company with the people who review them.
type reviews struct {
	library
	people map[string]*sweepClient
	ids    map[string]int64
}

func newReviews(t *testing.T, f *httpSuite, company int64, names ...string) *reviews {
	x := &reviews{library: library{f, company}, people: map[string]*sweepClient{}, ids: map[string]int64{}}
	for _, name := range names {
		permissions := writer
		if strings.HasPrefix(name, "admin") {
			permissions = append([]string{"documents.admin"}, writer...)
		}
		x.ids[name] = f.user(name, company, permissions...)
		x.people[name] = f.signIn(name)
	}
	return x
}

// process is another process of the web application, next to the one of the suite.
func (f *httpSuite) process(log slog.Handler) http.Handler {
	cfg, err := app.LoadConfig()
	require.NoError(f.t, err)
	router, cleanup, err := buildRouter(f.t.Context(), cfg, slog.New(log))
	require.NoError(f.t, err)
	f.t.Cleanup(cleanup)
	return router
}

// versionPath is the address of a version for what a review does.
func (x *reviews) versionPath(version int64) string {
	return fmt.Sprintf("/documents/library/%d/versions/%d", x.id(`SELECT document_id FROM document_versions WHERE id=$1`, version), version)
}

func (x *reviews) controlPath(version int64) string {
	return strings.Replace(x.versionPath(version), "/library/", "/control/", 1)
}

// does sends a form after the messages of what was done before are read, so that the page shows the message about it.
func does(c *sweepClient, path string, form url.Values) string {
	for strings.Contains(page(c, "/profile"), `id="server-flash"`) {
	}
	_, body := c.tell(path, form)
	return body
}

// ask submits a version, and expects what the page says then.
func (x *reviews) ask(name string, version int64, reviewers []string, form url.Values, says string) {
	x.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	form["reviewer"] = []string{"", ""} // lines that nobody has filled in
	for _, reviewer := range reviewers {
		form.Add("reviewer", fmt.Sprint(x.ids[reviewer]))
	}
	require.Contains(x.t, does(x.people[name], x.versionPath(version)+"/submit-review", form), says)
}

// step is the open step of a reviewer.
func (x *reviews) step(name string, version int64) string {
	return x.text(`SELECT COALESCE(MAX(id),0)::text FROM document_review_steps WHERE document_version_id=$1 AND (reviewer_user_id=$2 OR reviewer_user_id IS NULL)`, version, x.ids[name])
}

func (x *reviews) decide(name string, version int64, decision, comment, says string) {
	x.t.Helper()
	require.Contains(x.t, does(x.people[name], x.versionPath(version)+"/review", url.Values{"step_id": {x.step(name, version)}, "decision": {decision}, "comments": {comment}}), says)
}

func (x *reviews) state(version int64) string {
	return x.text(`SELECT v.status||COALESCE((SELECT ': '||STRING_AGG(COALESCE(u.name,'anybody')||' '||s.status,', ' ORDER BY s.step_order) FROM document_review_steps s LEFT JOIN users u ON u.id=s.reviewer_user_id WHERE s.document_version_id=v.id),'') FROM document_versions v WHERE v.id=$1`, version)
}

// entry gives or refuses somebody an access to a document, and returns it.
func (x *reviews) entry(document int64, name, permission, effect string) int64 {
	x.t.Helper()
	body := does(x.people["admin"], fmt.Sprintf("/documents/library/%d/acl", document), url.Values{"principal": {fmt.Sprintf("USER:%d", x.ids[name])}, "permission": {permission}, "effect": {effect}})
	require.Contains(x.t, body, "Access entry added")
	return x.id(`SELECT MAX(id) FROM document_acls WHERE document_id=$1`, document)
}

// dismiss ends what somebody may do in the company, as whoever manages accounts does.
func (x *reviews) dismiss(name string) {
	x.t.Helper()
	if x.people["boss"] == nil {
		x.user("boss", x.company, append(slices.Clone(administrator), writer...)...) // nobody ends rights that they do not hold
		x.people["boss"] = x.signIn("boss")
	}
	body := does(x.people["boss"], fmt.Sprintf("/access/assignments/%d/end", x.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2`, x.ids[name], x.company)), url.Values{"person": {fmt.Sprint(x.ids[name])}})
	require.Contains(x.t, body, "Role ended")
}

// TestSeveralPeopleReviewAVersion together or in turn, all of them or a number of them, and never its author.
func TestSeveralPeopleReviewAVersion(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		x := newReviews(t, f, company, "admin", "admin2", "ada", "ben", "cai", "dee")
		x.ids["away"] = f.user("away", other, writer...)
		x.ids["reader"] = f.user("reader", company, "documents.view")
		x.ids["denied"] = f.user("denied", company, writer...)
		x.ids["gone"] = f.user("gone", company, writer...)
		f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, x.ids["gone"])
		admin := x.people["admin"]
		doc := x.document(admin, "Quality manual", 0)
		x.entry(doc, "denied", "APPROVE", "DENY")
		version := x.version(admin, doc)

		// The page offers whoever may review it, and only them.
		offer := page(admin, x.controlPath(version)+"/review")
		for name, offered := range map[string]bool{"ada": true, "ben": true, "cai": true, "dee": true, "admin": false, "away": false, "reader": false, "denied": false, "gone": false} {
			require.Equal(t, offered, strings.Contains(offer, fmt.Sprintf(`<option value="%d">`, x.ids[name])), name)
		}
		for _, name := range []string{"admin", "away", "reader", "denied", "gone"} {
			x.ask("admin", version, []string{"ada", name}, nil, "Somebody who was chosen cannot review this version")
		}
		x.ask("admin", version, []string{"ada", "ada"}, nil, "reviews this version already")
		x.ask("admin", version, []string{"ada", "ben"}, url.Values{"needed": {"3"}}, "no more approvals than reviewers")
		x.ask("admin", version, []string{"ada", "ben"}, url.Values{"needed": {"0"}}, "no more approvals than reviewers")
		x.ask("admin", version, []string{"ada"}, url.Values{"due_on": {shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)}}, "due in the past")
		require.Equal(t, "DRAFT", x.state(version))

		// All of them, together, by a day.
		due := shared.BusinessToday().AddDate(0, 0, 5)
		x.ask("admin", version, []string{"ada", "ben", "cai"}, url.Values{"due_on": {due.Format(time.DateOnly)}}, "submitted for review")
		x.ask("admin", version, []string{"dee"}, nil, "not open")
		require.Equal(t, "UNDER_REVIEW: ada PENDING, ben PENDING, cai PENDING", x.state(version))
		require.Equal(t, due.Format(time.DateOnly), x.text(`SELECT STRING_AGG(DISTINCT (due_at AT TIME ZONE 'Asia/Jakarta')::date::text,',') FROM document_review_steps WHERE document_version_id=$1`, version), "as the daily list of what is due reads it")
		x.decide("ada", version, "APPROVED", "fine", "Your approval is recorded")
		require.Equal(t, "UNDER_REVIEW: ada APPROVED, ben PENDING, cai PENDING", x.state(version))
		x.decide("ada", version, "REJECTED", "or not", "You have decided already")
		// Whoever was not asked does not decide in the place of somebody who was, not even an administrator of documents.
		for _, name := range []string{"dee", "admin"} {
			require.Regexp(t, "belongs to somebody else|author of a version", does(x.people[name], x.versionPath(version)+"/review", url.Values{"step_id": {x.step("ben", version)}, "decision": {"APPROVED"}}))
		}
		// Ben has no time. Nobody but Ben and an administrator gives their place away, and not to somebody who has one.
		pass := func(name, of, to, says string) {
			t.Helper()
			require.Contains(t, does(x.people[name], x.controlPath(version)+"/pass-on", url.Values{"step_id": {x.step(of, version)}, "reviewer": {fmt.Sprint(x.ids[to])}, "reason": {"on leave"}}), says)
		}
		pass("cai", "ben", "dee", "belongs to somebody else")
		pass("ben", "ben", "cai", "reviews this version already")
		pass("ben", "ben", "admin", "cannot review this version")
		pass("ben", "ben", "denied", "cannot review this version")
		pass("ben", "ben", "dee", "The review was passed on")
		pass("ben", "ben", "dee", "not open")
		pass("ada", "ada", "dee", "not open")
		require.Contains(t, page(x.people["dee"], x.controlPath(version)+"/review"), "on leave")
		x.decide("ben", version, "APPROVED", "", "not open")
		x.decide("cai", version, "APPROVED", "", "is recorded")
		x.decide("dee", version, "APPROVED", "", "is recorded")
		require.Equal(t, "APPROVED: ada APPROVED, ben PASSED_ON, cai APPROVED, dee APPROVED", x.state(version))
		require.EqualValues(t, x.ids["dee"], f.id(`SELECT approved_by FROM document_versions WHERE id=$1 AND approved_at IS NOT NULL`, version))

		// In turn, and two of three are enough.
		version = x.version(admin, doc)
		x.ask("admin", version, []string{"cai", "ada", "ben"}, url.Values{"order": {"turn"}, "needed": {"2"}}, "submitted for review")
		require.Equal(t, "UNDER_REVIEW: cai PENDING, ada WAITING, ben WAITING", x.state(version))
		x.decide("ada", version, "APPROVED", "", "not your turn yet")
		require.NotContains(t, page(x.people["ada"], x.controlPath(version)+"/review"), `name="decision"`)
		pass("admin", "ada", "dee", "does not replace its reviewers") // Ada is away, but it is the version of this administrator
		require.NotContains(t, page(admin, x.controlPath(version)+"/review"), "?pass=")
		pass("admin2", "ada", "dee", "The review was passed on")
		x.decide("cai", version, "APPROVED", "", "is recorded")
		require.Equal(t, "UNDER_REVIEW: cai APPROVED, ada PASSED_ON, ben WAITING, dee PENDING", x.state(version), "whoever takes a place takes its turn")
		x.decide("dee", version, "APPROVED", "", "is recorded")
		require.Equal(t, "APPROVED: cai APPROVED, ada PASSED_ON, ben SKIPPED, dee APPROVED", x.state(version))

		// One who asks for changes ends it, and says why.
		version = x.version(admin, doc)
		x.ask("admin", version, []string{"ada", "ben", "cai"}, url.Values{"needed": {"1"}}, "submitted for review")
		x.decide("ben", version, "REJECTED", " ", "Say what has to change")
		x.decide("ben", version, "REJECTED", strings.Repeat("x", 2001), "too long")
		x.decide("ben", version, "REJECTED", "Clause 4 is wrong", "request for changes is recorded")
		require.Equal(t, "REJECTED: ada SKIPPED, ben REJECTED, cai SKIPPED", x.state(version))
		require.Contains(t, page(admin, x.controlPath(version)+"/review"), "Clause 4 is wrong")
		x.decide("ada", version, "APPROVED", "", "not open")

		// A review of an earlier release has no row of its own: whoever took a place over is enough.
		version = x.version(admin, doc)
		x.ask("admin", version, []string{"ada"}, nil, "submitted for review")
		f.exec(`DELETE FROM document_reviews WHERE document_version_id=$1`, version)
		pass("ada", "ada", "dee", "The review was passed on")
		x.decide("dee", version, "APPROVED", "", "is recorded")
		require.Equal(t, "APPROVED: ada PASSED_ON, dee APPROVED", x.state(version))

		// Nobody in particular: anybody who may, but not its author, although they administer documents.
		version = x.version(admin, doc)
		x.ask("admin", version, nil, nil, "submitted for review")
		x.decide("admin", version, "APPROVED", "", "author of a version does not")
		x.decide("admin", version, "REJECTED", "mine", "author of a version does not")
		require.NotContains(t, page(admin, x.controlPath(version)+"/review"), `name="decision"`)
		require.Equal(t, "UNDER_REVIEW: anybody PENDING", x.state(version))

		// A newer version ends the review of the one before, which nobody can review any more.
		newer := x.version(admin, doc)
		require.Equal(t, "DRAFT: anybody SKIPPED", x.state(version))
		x.decide("cai", version, "APPROVED", "", "not open")
		x.ask("admin", version, []string{"cai"}, nil, "There is a newer version")
		text := page(x.people["cai"], x.controlPath(version)+"/review")
		require.Contains(t, text, "This review ended because version 6 was uploaded")
		require.NotContains(t, text, `name="reviewer"`)
		x.ask("admin", newer, []string{"cai"}, nil, "submitted for review")

		// A right can end after somebody was chosen: they do not decide, and the page says that they cannot.
		version = x.version(admin, doc)
		x.ask("admin", version, []string{"cai", "ben"}, url.Values{"order": {"turn"}}, "submitted for review")
		const unable = "Can no longer review it"
		require.NotContains(t, page(admin, x.controlPath(version)+"/review"), unable)
		x.entry(doc, "ben", "READ", "DENY")
		x.decide("cai", version, "APPROVED", "", "is recorded")
		require.Equal(t, "UNDER_REVIEW: cai APPROVED, ben PENDING", x.state(version))
		require.Contains(t, page(admin, x.controlPath(version)+"/review"), unable)
		require.Equal(t, http.StatusSeeOther, x.people["ben"].do(http.MethodPost, x.versionPath(version)+"/review", url.Values{"step_id": {x.step("ben", version)}, "decision": {"APPROVED"}}, nil).Code)
		require.Equal(t, "UNDER_REVIEW: cai APPROVED, ben PENDING", x.state(version), "the access entry decides, not the invitation")
		pass("admin2", "ben", "dee", "The review was passed on")
		require.NotContains(t, page(admin, x.controlPath(version)+"/review"), unable)
		x.dismiss("dee")
		require.Contains(t, page(admin, x.controlPath(version)+"/review"), unable, "a role that has ended counts as well")
		x.people["dee"].do(http.MethodPost, x.versionPath(version)+"/review", url.Values{"step_id": {x.step("dee", version)}, "decision": {"APPROVED"}}, nil)
		require.Equal(t, "UNDER_REVIEW: cai APPROVED, ben PASSED_ON, dee PENDING", x.state(version))

		require.EqualValues(t, 7, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='document' AND entity_id=$1::text AND action='documents.review_asked'`, fmt.Sprint(doc)))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='document' AND entity_id=$1::text AND action='documents.review_ended'`, fmt.Sprint(doc)))
		require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='document' AND entity_id=$1::text AND action='documents.review_passed_on'`, fmt.Sprint(doc)))
	})
}

// TestReviewersAtTheSameTime: whoever comes first counts, and nothing is decided twice or halfway.
func TestReviewersAtTheSameTime(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	x := newReviews(t, f, company, "author", "ada", "ben", "cai")
	author := x.people["author"]
	doc := x.document(author, "Policy", 0)
	peer := 700000
	send := func(wg *sync.WaitGroup, name, path string, form url.Values) {
		peer += 1000
		own := peer
		c := *x.people[name]
		c.peer = &own
		form = maps.Clone(form) // each request puts its token in
		wg.Go(func() { c.do(http.MethodPost, path, form, nil) })
	}
	decision := func(name string, version int64, decision string) (string, url.Values) {
		return x.versionPath(version) + "/review", url.Values{"step_id": {x.step(name, version)}, "decision": {decision}, "comments": {"why"}}
	}
	outcomes := map[string]int{}
	for i := range 10 {
		// Two of three approve, all at once: one of them is no longer needed, or was not.
		version := x.version(author, doc)
		x.ask("author", version, []string{"ada", "ben", "cai"}, url.Values{"needed": {"2"}}, "submitted for review")
		var wg sync.WaitGroup
		for _, name := range []string{"ada", "ben", "cai"} {
			path, form := decision(name, version, "APPROVED")
			send(&wg, name, path, form)
		}
		wg.Wait()
		require.Equal(t, "APPROVED 2 1", f.text(`SELECT v.status||' '||COUNT(*) FILTER (WHERE s.status='APPROVED')||' '||COUNT(*) FILTER (WHERE s.status='SKIPPED') FROM document_versions v JOIN document_review_steps s ON s.document_version_id=v.id WHERE v.id=$1 GROUP BY v.status`, version))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM document_review_decisions d JOIN document_review_steps s ON s.id=d.review_step_id WHERE s.document_version_id=$1`, version))

		// The same person from two windows, and a new version at the same moment.
		version = x.version(author, doc)
		x.ask("author", version, []string{"ada"}, nil, "submitted for review")
		path, form := decision("ada", version, []string{"APPROVED", "REJECTED"}[i%2])
		send(&wg, "ada", path, form)
		send(&wg, "ada", path, form)
		own := peer + 500
		uploader := *author
		uploader.peer = &own
		wg.Go(func() {
			uploader.upload(t, fmt.Sprintf("/documents/library/%d/versions", doc), "next.txt", "x", "next")
		})
		wg.Wait()
		state := x.state(version)
		require.Contains(t, []string{"APPROVED: ada APPROVED", "REJECTED: ada REJECTED", "DRAFT: ada SKIPPED"}, state)
		outcomes[strings.Fields(state)[0]]++
		require.LessOrEqual(t, f.id(`SELECT COUNT(*) FROM document_review_decisions d JOIN document_review_steps s ON s.id=d.review_step_id WHERE s.document_version_id=$1`, version), int64(1))

		// Two give their places to the same person.
		version = x.version(author, doc)
		x.ask("author", version, []string{"ada", "ben"}, nil, "submitted for review")
		for _, name := range []string{"ada", "ben"} {
			send(&wg, name, x.controlPath(version)+"/pass-on", url.Values{"step_id": {x.step(name, version)}, "reviewer": {fmt.Sprint(x.ids["cai"])}})
		}
		wg.Wait()
		require.Regexp(t, "^UNDER_REVIEW: ada (PASSED_ON, ben PENDING|PENDING, ben PASSED_ON), cai PENDING$", x.state(version))
	}
	t.Log(outcomes)
}

// TestCommentsOnAVersion are read by whoever may read the document, answered and settled, and stand nowhere else.
func TestCommentsOnAVersion(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		f.router = f.process(slog.Default().Handler())
		company, _, _ := f.company("A")
		other, customer, _ := f.company("B")
		x := newReviews(t, f, company, "admin", "ada", "ben")
		for name, permission := range map[string]string{"reader": "documents.view", "clerk": "sales.order.view"} {
			f.user(name, company, permission)
			x.people[name] = f.signIn(name)
		}
		f.user("away", other, append([]string{"documents.admin"}, writer...)...)
		guest := f.user("guest", other)
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, other, guest, customer)
		x.people["away"], x.people["guest"] = f.signIn("away"), f.signIn("guest")
		admin, ada, ben := x.people["admin"], x.people["ada"], x.people["ben"]
		doc := x.document(admin, "Lease", 0)
		version := x.version(admin, doc)
		at := x.controlPath(version)
		say := func(c *sweepClient, form url.Values, says string) int64 {
			t.Helper()
			require.Contains(t, does(c, at+"/comments", form), says)
			return f.id(`SELECT COALESCE(MAX(id),0) FROM document_comments WHERE document_version_id=$1`, version)
		}
		settle := func(c *sweepClient, comment int64, settled, says string) {
			t.Helper()
			require.Contains(t, does(c, fmt.Sprintf("/documents/control/%d/comments/%d/settle", doc, comment), url.Values{"settled": {settled}}), says)
		}

		first := say(ada, url.Values{"body": {"The rent is <b>zebrawood</b>"}, "page": {"3"}, "place": {"Pasal 4 / 5"}}, "Comment added")
		say(ada, url.Values{"body": {" "}}, "Write the comment")
		say(ada, url.Values{"body": {"x"}, "page": {"-1"}}, "The page is not valid")
		say(ada, url.Values{"body": {"x"}, "page": {"three"}}, "The page is not valid")
		say(ada, url.Values{"body": {strings.Repeat("é", 2001)}}, "too long")
		answer := say(ben, url.Values{"body": {"It is ironwood"}, "comment_id": {fmt.Sprint(first)}, "page": {"9"}}, "Comment added")
		say(ada, url.Values{"body": {"x"}, "comment_id": {fmt.Sprint(answer)}}, "Comment not found")
		text := page(x.people["reader"], at+"/review")
		for _, part := range []string{"The rent is &lt;b&gt;zebrawood&lt;/b&gt;", "Page 3", "Pasal 4 / 5", "It is ironwood", ">ada<", ">ben<"} {
			require.Contains(t, text, part)
		}
		require.NotContains(t, text, "Page 9")

		// Who only reads does not write, and those without the document learn nothing of it.
		require.NotContains(t, text, `name="body"`)
		require.NotContains(t, text, "/settle")
		for name, code := range map[string]int{"reader": http.StatusOK, "clerk": http.StatusForbidden, "away": http.StatusNotFound, "guest": http.StatusNotFound} {
			c := x.people[name]
			w := c.do(http.MethodGet, at+"/review", nil, http.Header{"Accept": {"text/html"}})
			require.Equal(t, code, w.Code, name)
			require.Equal(t, code == http.StatusOK, strings.Contains(w.Body.String(), "zebrawood"), name)
			require.NotEqual(t, http.StatusSeeOther, c.do(http.MethodPost, at+"/comments", url.Values{"body": {"from " + name}}, nil).Code, name)
			require.NotEqual(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/documents/control/%d/comments/%d/settle", doc, first), nil, nil).Code, name)
		}
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM document_comments WHERE document_version_id=$1 AND settled_at IS NULL`, version))

		// Settled by somebody else, once; opened again before the next answer.
		settle(ben, first, "1", "The comment is settled")
		settle(ada, first, "1", "The comment is settled")
		require.Equal(t, "ben", f.text(`SELECT u.name FROM document_comments c JOIN users u ON u.id=c.settled_by WHERE c.id=$1`, first))
		settle(ada, answer, "1", "Comment not found")
		say(ada, url.Values{"body": {"late"}, "comment_id": {fmt.Sprint(first)}}, "open it again first")
		require.Contains(t, page(ada, at+"/review"), "1 settled")
		settle(ada, first, "0", "open again")
		say(ada, url.Values{"body": {"late"}, "comment_id": {fmt.Sprint(first)}}, "Comment added")

		// The same form twice is one comment.
		form := url.Values{"body": {"twice"}, "once": {"mark-" + f.suffix}}
		say(ada, form, "Comment added")
		say(ada, form, "recorded already")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM document_comments WHERE body='twice' AND document_version_id=$1`, version))

		// Another document of the company does not reach it.
		elsewhere := x.document(admin, "Other", 0)
		require.Contains(t, does(ada, fmt.Sprintf("/documents/control/%d/comments/%d/settle", elsewhere, first), nil), "Comment not found")
		require.Contains(t, does(ada, x.controlPath(x.version(admin, elsewhere))+"/comments", url.Values{"body": {"x"}, "comment_id": {fmt.Sprint(first)}}), "Comment not found")

		// An access entry closes it, and an archived document takes none.
		x.entry(doc, "ben", "READ", "DENY")
		require.Equal(t, http.StatusNotFound, ben.do(http.MethodGet, at+"/review", nil, nil).Code)
		_, _ = ben.tell(at+"/comments", url.Values{"body": {"sneaked in"}})
		_, _ = admin.tell(fmt.Sprintf("/documents/control/%d/archive", doc), url.Values{"action": {"archive"}})
		say(ada, url.Values{"body": {"too late"}}, "archived")
		text = page(ada, at+"/review")
		require.Contains(t, text, "zebrawood")
		require.NotRegexp(t, `<form [^>]*action="/documents/`, text)
		require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM document_comments WHERE body IN ('sneaked in','too late') OR body LIKE 'from %'`))
		_, _ = admin.tell(fmt.Sprintf("/documents/control/%d/archive", doc), url.Values{"action": {"restore"}})

		// Five hundred are enough for a page.
		f.exec(`INSERT INTO document_comments(company_id,document_version_id,body,written_by) SELECT $1,$2,'many',$3 FROM generate_series(1,500-(SELECT COUNT(*) FROM document_comments WHERE document_version_id=$2))`, company, version, x.ids["ada"])
		say(ada, url.Values{"body": {"x"}}, "500 comments already")

		// What people wrote stands in no notice, mail, trail or log.
		require.Zero(t, f.id(`SELECT COUNT(*) FROM notifications WHERE title||body ~ 'wood'`))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE meta::text ~ 'wood'`))
		for _, mail := range f.mails() {
			require.NotContains(t, mail.Subject+mail.Body, "wood")
		}
	})
	require.Contains(t, log.String(), "document change refused", "the log is the one of the application")
	require.NotContains(t, log.String(), "wood")
}

// poll asks as an open page does, and returns the answer with the parts that came.
func poll(c *sweepClient, path string, marks map[string]string) (int, map[string]string) {
	var has []string
	for name, mark := range marks {
		has = append(has, name+":"+mark)
	}
	w := c.do(http.MethodGet, path+"/live", nil, http.Header{"Accept": {"application/json"}, "X-Live-Marks": {strings.Join(has, " ")}})
	var answer struct {
		Parts []struct{ Name, Mark, HTML string }
	}
	came := map[string]string{}
	if w.Code == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &answer) == nil {
		for _, part := range answer.Parts {
			marks[part.Name], came[part.Name] = part.Mark, part.HTML
		}
	}
	return w.Code, came
}

// opens loads the page as a browser does, and returns the marks of its parts.
func opens(t *testing.T, c *sweepClient, path string) map[string]string {
	t.Helper()
	marks := map[string]string{}
	for _, part := range regexp.MustCompile(`data-live-part="(\w+)" data-live-mark="(\w*)"`).FindAllStringSubmatch(page(c, path+"/review"), -1) {
		marks[part[1]] = part[2]
	}
	require.Len(t, marks, 5)
	return marks
}

// TestAnOpenPageShowsWhatOthersDo without being loaded again, also when they use another process of the web
// application, and until the session, the permission or the access entry ends.
func TestAnOpenPageShowsWhatOthersDo(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		other, _, _ := f.company("B")
		x := newReviews(t, f, company, "admin", "author", "ada", "ben")
		f.user("away", other, writer...)
		guest := f.user("guest", company)
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, guest, customer)
		// Ben uses another process, with the same database and the same Redis.
		x.people["ben"].handler = f.process(slog.DiscardHandler)
		author, ada, ben := x.people["author"], x.people["ada"], x.people["ben"]
		doc := x.document(author, "Recipe", 0)
		version := x.version(author, doc)
		at := x.controlPath(version)

		marks := opens(t, ada, at)
		code, came := poll(ada, at, marks)
		require.Equal(t, http.StatusNoContent, code, came)

		// Status: it is Ada's turn as soon as the author has asked.
		x.ask("author", version, []string{"ada", "ben"}, url.Values{"order": {"turn"}}, "submitted for review")
		code, came = poll(ada, at, marks)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, came["review"], "Under review")
		require.Contains(t, came["decide"], `name="decision"`)
		require.Contains(t, came, "ask", "the form for asking goes")
		require.NotContains(t, came, "comments", "only what is new comes")
		require.Contains(t, came["people"], "author", "whoever has just had the page is there")
		require.NotContains(t, came["people"], "ada", "oneself is not somebody else")

		// Who is there, and comments, from the other process.
		theirs := opens(t, ben, at)
		_, _ = ben.tell(at+"/comments", url.Values{"body": {"Less salt"}, "page": {"2"}})
		code, came = poll(ada, at, marks)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, came["people"], "ben")
		require.Contains(t, came["comments"], "Less salt")
		require.NotContains(t, came, "review")
		code, _ = poll(ada, at, marks)
		require.Equal(t, http.StatusNoContent, code)
		x.decide("ada", version, "APPROVED", "", "is recorded")
		code, came = poll(ben, at, theirs)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, came["decide"], `name="decision"`, "now it is their turn")

		// Their server starts again. The page goes on where it was: nothing of it was kept there.
		ben.handler = f.process(slog.DiscardHandler)
		code, came = poll(ben, at, theirs)
		require.Equal(t, http.StatusNoContent, code, came)
		_, _ = ada.tell(at+"/comments", url.Values{"body": {"After the restart"}})
		_, came = poll(ben, at, theirs)
		require.Contains(t, came["comments"], "After the restart")

		// After a while without a question somebody is no longer there.
		client := redis.NewClient(&redis.Options{Addr: f.redis})
		defer func() { _ = client.Close() }()
		key := fmt.Sprintf("documents:audience:%d:%d", company, doc)
		require.NoError(t, client.ZIncrBy(t.Context(), key, -41, fmt.Sprint(x.ids["ben"])).Err())
		_, came = poll(ada, at, marks)
		require.Contains(t, came, "people")
		require.NotContains(t, came["people"], "ben")
		require.LessOrEqual(t, client.TTL(t.Context(), key).Val(), 40*time.Second, "nothing of it stays")

		// Nobody else gets it, and it ends for those who had it.
		for name, want := range map[string]int{"away": http.StatusNotFound, "guest": http.StatusForbidden} {
			code, came = poll(f.signIn(name), at, map[string]string{})
			require.Equal(t, want, code, name)
			require.Empty(t, came)
		}
		entry := x.entry(doc, "ben", "READ", "DENY")
		code, came = poll(ben, at, theirs)
		require.Equal(t, http.StatusNotFound, code, "the access entry")
		require.Empty(t, came)
		require.Contains(t, does(x.people["admin"], fmt.Sprintf("/documents/control/%d/access/%d/remove", doc, entry), nil), "Access entry removed")
		code, _ = poll(ben, at, theirs)
		require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, code)
		x.dismiss("ben")
		code, came = poll(ben, at, theirs)
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, code, "the permission")
		require.Empty(t, came)
		ada.do(http.MethodPost, "/auth/logout", nil, nil)
		code, came = poll(ada, at, marks)
		require.Equal(t, http.StatusUnauthorized, code, "the session")
		require.Empty(t, came)
		f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, x.ids["author"])
		code, _ = poll(author, at, map[string]string{})
		require.Equal(t, http.StatusUnauthorized, code, "the account")
	})
}

// TestOpenPagesTakeLittle: a person may ask only so often, and all of them together hold only so many connections.
func TestOpenPagesTakeLittle(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	x := newReviews(t, f, company, "author", "ada")
	doc := x.document(x.people["author"], "Recipe", 0)
	at := x.controlPath(x.version(x.people["author"], doc))
	ada := x.people["ada"]
	codes := map[int]int{}
	for range 90 {
		code, _ := poll(ada, at, map[string]string{})
		codes[code]++
	}
	require.Equal(t, 90, codes[http.StatusOK]+codes[http.StatusTooManyRequests], codes)
	require.InDelta(t, 60, codes[http.StatusOK], 10, "a new minute may begin meanwhile")
	require.Equal(t, http.StatusOK, ada.do(http.MethodGet, at+"/review", nil, nil).Code, "the page itself still opens")

	// The database is slow: some questions wait for it with a quarter of the connections, and the others are sent away.
	atOnce := max(1, int(f.pool.Config().MaxConns)/4) // the application reads the same address
	people := 3*atOnce + 6
	clients := make([]*sweepClient, people)
	for i := range clients {
		name := fmt.Sprint("viewer", i)
		f.user(name, company, "documents.view")
		clients[i] = f.signIn(name)
		own := 900000 + 1000*i
		clients[i].peer = &own
	}
	release := f.hold(`LOCK TABLE document_comments IN ACCESS EXCLUSIVE MODE`)
	answers := make(chan int, people)
	for _, c := range clients {
		go func() {
			code, _ := poll(c, at, map[string]string{})
			answers <- code
		}()
	}
	for range people - atOnce {
		select {
		case code := <-answers:
			require.Equal(t, http.StatusTooManyRequests, code)
		case <-time.After(20 * time.Second):
			t.Fatal("too many questions wait")
		}
	}
	require.Equal(t, http.StatusOK, x.people["author"].do(http.MethodGet, "/documents/library", nil, nil).Code, "the others work on")
	release()
	for range atOnce {
		require.Equal(t, http.StatusOK, <-answers)
	}
}

// TestTheCertifiedProfileKeepsItsReviews: one step for anybody, the author included, that a newer version does not end.
func TestTheCertifiedProfileKeepsItsReviews(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	x := newReviews(t, f, company, "author", "ada")
	author := x.people["author"]
	doc := x.document(author, "Plan", 0)
	version := x.version(author, doc)
	body := does(author, x.versionPath(version)+"/submit-review", url.Values{"reviewer": {fmt.Sprint(x.ids["ada"])}, "order": {"turn"}, "needed": {"1"}})
	require.Contains(t, body, "Version 1 submitted for review")
	require.Contains(t, body, `name="step_id"`)
	require.NotContains(t, body, "/documents/control")
	x.version(author, doc)
	require.Equal(t, "UNDER_REVIEW: anybody PENDING", x.state(version))
	body = does(author, x.versionPath(version)+"/review", url.Values{"step_id": {x.step("author", version)}, "decision": {"APPROVED"}})
	require.Contains(t, body, "Review decision APPROVED recorded")
	require.Equal(t, "APPROVED: anybody APPROVED", x.state(version))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM document_reviews WHERE company_id=$1`, company))
	for _, path := range []string{"/review", "/live"} {
		require.Equal(t, http.StatusNotFound, author.do(http.MethodGet, x.controlPath(version)+path, nil, nil).Code)
	}
	require.Equal(t, http.StatusNotFound, author.do(http.MethodPost, x.controlPath(version)+"/comments", url.Values{"body": {"x"}}, nil).Code)
}

// TestAReviewFromBeforeGoesOn: the profile v0.10-core, and every release before, asked nobody in particular.
func TestAReviewFromBeforeGoesOn(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	x := newReviews(t, f, company, "author", "ada")
	author := x.people["author"]
	doc := x.document(author, "Plan", 0)
	older := documents.NewService(documents.NewRepository(f.pool), nil)
	submitted := func() int64 {
		version := x.version(author, doc)
		_, err := older.SubmitForReview(t.Context(), company, version, x.ids["author"])
		require.NoError(t, err)
		return version
	}
	version := submitted()
	require.Contains(t, page(x.people["ada"], x.controlPath(version)+"/review"), "Anybody who may review")
	x.decide("author", version, "APPROVED", "", "author of a version does not")
	x.decide("ada", version, "APPROVED", "", "is recorded")
	require.Equal(t, "APPROVED: anybody APPROVED", x.state(version))
	version = submitted()
	x.version(author, doc)
	require.Equal(t, "DRAFT: anybody SKIPPED", x.state(version), "a newer version ends it like any other")
}
