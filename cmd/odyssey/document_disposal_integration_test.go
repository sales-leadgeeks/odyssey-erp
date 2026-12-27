//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

// watchedStore notes what is deleted, and fails while broken is set.
type watchedStore struct {
	storage.Storage
	mu      sync.Mutex
	broken  bool
	missing bool
	during  func()
	deleted []string
}

func (s *watchedStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.during != nil {
		s.during()
	}
	if s.broken {
		return io.ErrUnexpectedEOF
	}
	if s.missing {
		return storage.ErrNotFound{Key: key}
	}
	s.deleted = append(s.deleted, key)
	return nil
}

func (s *watchedStore) Get(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}

const retentionPage = "/documents/control/retention"

// TestDocumentsAreDisposedOfByDecision: a policy proposes, somebody decides, a legal hold wins over both, and then the
// file and its text are gone while the row of the version tells what it was.
func TestDocumentsAreDisposedOfByDecision(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		administrator := append([]string{"documents.admin"}, writer...)
		f.user("writer", company, writer...)
		boss := f.user("boss", company, administrator...)
		f.user("second", company, administrator...)
		f.user("away", other, administrator...)
		system := f.user("system", company)
		w, b, second, away := f.signIn("writer"), f.signIn("boss"), f.signIn("second"), f.signIn("away")
		l := library{f, company}
		store := &watchedStore{}
		worker := documents.NewService(documents.NewRepository(f.pool), store).KeepRetention(system, true)
		night := func() {
			t.Helper()
			require.NoError(t, worker.ProcessRetentionAndDispositions(t.Context()))
		}
		// A path that ends in /decide starts with the requests that it is about.
		did := func(c *sweepClient, path string, form url.Values, says string) {
			t.Helper()
			if which, found := strings.CutSuffix(path, "/decide"); found {
				form, path = maps.Clone(form), "/decide"
				form.Set("request_id", strings.Trim(which, "/"))
			}
			_, body := c.tell(retentionPage+path, form)
			require.Contains(t, body, says)
		}
		requests := func(version int64) string {
			return f.text(`SELECT COALESCE(STRING_AGG(status,' ' ORDER BY id),'none') FROM disposition_requests WHERE document_version_id=$1`, version)
		}

		contract := l.document(w, "Contract", 0)
		old := l.version(w, contract)
		draft := l.version(w, contract)
		note := l.document(w, "Note", 0)
		kept := l.version(w, note)
		category := f.id(`SELECT category_id FROM documents WHERE id=$1`, contract)
		f.exec(`UPDATE document_versions SET created_at=NOW()-INTERVAL '400 days' WHERE id=ANY($1)`, []int64{old, draft, kept})
		f.exec(`UPDATE document_versions SET status='PUBLISHED',effective_at=NOW()-INTERVAL '399 days' WHERE id=$1`, old)
		f.exec(`INSERT INTO doc_search_indices(document_id,document_version_id,title,content) VALUES($1,$2,'Contract','secret words') ON CONFLICT DO NOTHING`, contract, old)
		w.do(http.MethodPost, fmt.Sprintf("/documents/control/%d/versions/%d/comments", contract, old), url.Values{"body": {"About the secret words"}}, nil)

		// Who may not administer documents sees nothing of it.
		require.Equal(t, http.StatusForbidden, w.do(http.MethodGet, retentionPage, nil, nil).Code)
		require.Equal(t, http.StatusForbidden, w.do(http.MethodPost, retentionPage+"/holds", url.Values{}, nil).Code)
		policy := func(code, trigger, days string, category int64) url.Values {
			return url.Values{"code": {code}, "name": {"Policy " + code}, "trigger": {trigger}, "days": {days}, "category_id": {fmt.Sprint(category)}, "classification_id": {"0"}}
		}
		did(b, "/policies", policy("ALL", "CREATION", "3650", 0), "The policy was added")
		did(b, "/policies", policy("CTR", "CREATION", "365", category), "The policy was added")
		did(b, "/policies", policy("CTR", "CREATION", "1", 0), "The code is in use")
		did(b, "/policies", policy("BAD", "SOMETHING", "1", 0), "not valid")
		did(b, "/policies", policy("BAD", "CREATION", "0", 0), "not valid")
		require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, away.do(http.MethodPost, retentionPage+"/policies", policy("X", "CREATION", "1", category), nil).Code)
		require.Contains(t, b.do(http.MethodGet, fmt.Sprintf("/documents/library/%d/versions", note), nil, nil).Body.String(), "Kept until")

		// The one in force is used, the general policy keeps the note, and the draft is proposed.
		night()
		night()
		require.Equal(t, "none PENDING none", requests(old)+" "+requests(draft)+" "+requests(kept))
		page := b.do(http.MethodGet, retentionPage, nil, nil).Body.String()
		require.Contains(t, page, "Retention ended: Policy CTR")
		require.Contains(t, page, "The program, by a policy")
		request := func(version int64) string {
			return "/" + f.text(`SELECT MAX(id)::text FROM disposition_requests WHERE document_version_id=$1`, version) + "/decide"
		}
		keep := func(until time.Time, note string) url.Values {
			return url.Values{"decision": {"keep"}, "until": {until.Format(time.DateOnly)}, "note": {note}}
		}
		today := shared.BusinessToday()
		did(b, request(draft), keep(today.AddDate(1, 0, 0), ""), "Enter the reason")
		did(b, request(draft), keep(today, "needed"), "a day after today")
		did(b, request(draft), keep(today.AddDate(1, 0, 0), "needed"), "The version is kept")
		did(b, request(draft), url.Values{"decision": {"approve"}}, "decided already")
		night()
		require.Equal(t, "REJECTED", requests(draft), "not before that day")
		require.Contains(t, b.do(http.MethodGet, fmt.Sprintf("/documents/library/%d/versions", contract), nil, nil).Body.String(), today.AddDate(1, 0, 0).Format("02 Jan 2006"))
		f.exec(`UPDATE document_versions SET kept_until=CURRENT_DATE WHERE id=$1`, draft)
		night()
		require.Equal(t, "REJECTED PENDING", requests(draft))

		// Archived, the old one is no longer in use. A hold on the document comes first.
		_, body := b.tell(fmt.Sprintf("/documents/control/%d/archive", contract), url.Values{"action": {"archive"}})
		require.Contains(t, body, "The document is archived")
		number := f.text(`SELECT document_number FROM documents WHERE id=$1`, contract)
		hold := url.Values{"name": {"Case 7"}, "scope": {"DOCUMENT"}, "document_number": {number}, "reason": {"lawsuit"}}
		did(away, "/holds", hold, "was not found")
		did(b, "/holds", url.Values{"name": {"Case 7"}, "scope": {"DOCUMENT"}, "document_number": {number}}, "Enter the reason")
		did(b, "/holds", hold, "The hold is in force")
		did(b, "/holds", hold, "The name is in use")
		night()
		require.Equal(t, "none", requests(old))
		did(second, request(draft), url.Values{"decision": {"approve"}}, "Under a legal hold")
		dispose := fmt.Sprintf("/documents/control/%d/versions/%d/dispose", contract, old)
		_, body = b.tell(dispose, url.Values{"reason": {"over"}})
		require.Contains(t, body, "Under a legal hold")
		release := fmt.Sprintf("/holds/%d/release", f.id(`SELECT id FROM legal_holds WHERE company_id=$1`, company))
		require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, retentionPage+release, url.Values{"reason": {"x"}}, nil).Code)
		did(b, release, url.Values{"reason": {"settled"}}, "The hold was released")
		did(b, release, url.Values{"reason": {"settled"}}, "released already")

		// Proposed by a person, somebody else decides.
		_, body = b.tell(dispose, url.Values{"reason": {"over"}})
		require.Contains(t, body, "Disposal proposed")
		_, body = b.tell(dispose, url.Values{"reason": {"over"}})
		require.Contains(t, body, "proposed already")
		did(b, request(old), url.Values{"decision": {"approve"}}, "Somebody else decides your proposal")
		require.Equal(t, http.StatusBadRequest, away.do(http.MethodPost, retentionPage+"/decide", url.Values{"decision": {"approve"}, "request_id": {strings.Trim(strings.TrimSuffix(request(old), "/decide"), "/")}}, nil).Code)
		did(second, request(old), url.Values{"decision": {"approve"}}, "Disposal approved")

		// A hold that comes before the night still wins, and somebody has to decide again. A store that fails is
		// tried again.
		did(b, "/holds", url.Values{"name": {"Audit"}, "scope": {"COMPANY"}, "reason": {"audit"}}, "The hold is in force")
		night()
		require.Equal(t, "PENDING", requests(old))
		page = b.do(http.MethodGet, retentionPage, nil, nil).Body.String()
		require.Contains(t, page, "On hold")
		require.Contains(t, page, "Put on hold after the approval; decide again")
		did(b, fmt.Sprintf("/holds/%d/release", f.id(`SELECT id FROM legal_holds WHERE company_id=$1 AND name='Audit'`, company)), url.Values{"reason": {"done"}}, "The hold was released")
		night()
		require.Empty(t, store.deleted, "releasing a hold disposes of nothing")
		did(second, request(old), url.Values{"decision": {"approve"}}, "Disposal approved")
		reopen := strings.TrimSuffix("/requests"+request(old), "/decide") + "/reopen"
		require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, retentionPage+reopen, nil, nil).Code)
		did(b, reopen, nil, "The approval was taken back")
		did(b, reopen, nil, "not approved")
		night()
		require.Equal(t, "PENDING", requests(old))
		did(second, request(old), url.Values{"decision": {"approve"}}, "Disposal approved")
		store.broken = true
		require.Error(t, worker.ProcessRetentionAndDispositions(t.Context()))
		require.Equal(t, "APPROVED", requests(old))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, old), "nothing has changed")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM document_comments WHERE document_version_id=$1`, old))
		store.broken = false
		night()
		night()
		key := f.text(`SELECT b.storage_key FROM storage_blobs b JOIN document_versions v ON v.blob_id=b.id WHERE v.id=$1`, old)
		require.Equal(t, []string{key}, store.deleted)
		require.Equal(t, "EXECUTED", requests(old))
		require.Equal(t, "ARCHIVED true true true", f.text(`SELECT v.status||' '||(v.disposed_at IS NOT NULL)||' '||(q.execution_evidence->>'sha256'=b.checksum_sha256)||' '||(q.executed_by=$2) FROM document_versions v JOIN disposition_requests q ON q.id=v.disposition_request_id JOIN storage_blobs b ON b.id=v.blob_id WHERE v.id=$1`, old, system))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, old))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM document_comments WHERE document_version_id=$1`, old), "comments may repeat what the file said")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='documents.disposed' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(contract), company))
		gone := b.do(http.MethodGet, fmt.Sprintf("/documents/library/%d/versions/%d/download", contract, old), nil, nil)
		require.Equal(t, http.StatusGone, gone.Code)
		require.Contains(t, gone.Body.String(), "disposed of")
		_, body = second.tell(dispose, url.Values{"reason": {"again"}})
		require.Contains(t, body, "has been disposed of")

		// Stopping a policy withdraws what it proposed. The versions fall to the general one.
		require.True(t, strings.HasSuffix(requests(draft), "PENDING"))
		stop := fmt.Sprintf("/policies/%d/stop", f.id(`SELECT id FROM retention_policies WHERE company_id=$1 AND code='CTR'`, company))
		did(b, stop, nil, "The policy was stopped")
		require.True(t, strings.HasSuffix(requests(draft), "WITHDRAWN"), requests(draft))
		require.Equal(t, "ALL", f.text(`SELECT STRING_AGG(p.code,',') FROM document_retention r JOIN retention_policies p ON p.id=r.policy_id WHERE r.document_version_id=$1`, draft))

		// Approved and then brought back into use: it stays, until it is out of use again.
		f.exec(`UPDATE document_versions SET created_at=NOW()-INTERVAL '4000 days' WHERE id=$1`, kept)
		night()
		did(second, request(kept), url.Values{"decision": {"approve"}}, "Disposal approved")
		f.exec(`UPDATE document_versions SET status='PUBLISHED' WHERE id=$1`, kept)
		night()
		require.Equal(t, "WITHDRAWN", requests(kept))
		require.Len(t, store.deleted, 1)
		f.exec(`UPDATE document_versions SET status='DRAFT' WHERE id=$1`, kept)
		night()
		require.Equal(t, "WITHDRAWN PENDING", requests(kept))
		require.NotZero(t, boss)
	})
}

// TestWhatDisposalMustNotTake: what waits to be published, what lies below a category on hold, what another policy
// still keeps, and a document that somebody brings back meanwhile.
func TestWhatDisposalMustNotTake(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	f.user("writer", company, writer...)
	f.user("boss", company, append([]string{"documents.admin"}, writer...)...)
	f.user("second", company, append([]string{"documents.admin"}, writer...)...)
	system := f.user("system", company)
	w, b, second := f.signIn("writer"), f.signIn("boss"), f.signIn("second")
	l := library{f, company}
	store := &watchedStore{}
	worker := documents.NewService(documents.NewRepository(f.pool), store).KeepRetention(system, true)
	night := func() {
		t.Helper()
		require.NoError(t, worker.ProcessRetentionAndDispositions(t.Context()))
	}
	did := func(c *sweepClient, path string, form url.Values, says string) {
		t.Helper()
		_, body := c.tell(retentionPage+path, form)
		require.Contains(t, body, says)
	}
	state := func(version int64) string {
		return f.text(`SELECT COALESCE((SELECT STRING_AGG(status,' ' ORDER BY id) FROM disposition_requests WHERE document_version_id=$1),'none')`, version)
	}
	last := func(version int64) string {
		return f.text(`SELECT MAX(id)::text FROM disposition_requests WHERE document_version_id=$1`, version)
	}
	approve := func(versions ...int64) url.Values {
		form := url.Values{"decision": {"approve"}}
		for _, version := range versions {
			form.Add("request_id", last(version))
		}
		return form
	}
	policy := func(code, trigger, days string, category int64) {
		t.Helper()
		did(b, "/policies", url.Values{"code": {code}, "name": {"Policy " + code}, "trigger": {trigger}, "days": {days}, "category_id": {fmt.Sprint(category)}, "classification_id": {"0"}}, "The policy was added")
	}
	document := func(name string) int64 {
		id := l.document(w, name, 0)
		version := l.version(w, id)
		f.exec(`UPDATE document_versions SET created_at=NOW()-INTERVAL '4000 days' WHERE id=$1`, version)
		return version
	}

	// Approved for publication after its disposal was approved.
	waits := document("Waiting")
	plain := document("Plain")
	policy("ALL", "CREATION", "3650", 0)
	night()
	did(b, "/decide", url.Values{"decision": {"approve"}}, "Choose at least one")
	did(b, "/decide", approve(waits, plain), "Disposal approved")
	f.exec(`UPDATE document_versions SET status='APPROVED' WHERE id=$1`, waits)
	night()
	require.Equal(t, "WITHDRAWN EXECUTED", state(waits)+" "+state(plain))
	require.Len(t, store.deleted, 1)
	night()
	require.Equal(t, "WITHDRAWN", state(waits), "not proposed while it waits")

	// One of several that cannot be decided: none is, and the message names it.
	one := document("One")
	two := document("Two")
	night()
	f.exec(`UPDATE document_versions SET status='PUBLISHED' WHERE id=$1`, two)
	number := f.text(`SELECT d.document_number FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=$1`, two)
	did(b, "/decide", approve(one, two), number+" v1: A version in force")
	require.Equal(t, "PENDING PENDING", state(one)+" "+state(two))
	f.exec(`UPDATE document_versions SET status='DRAFT' WHERE id=$1`, two)

	// A hold on the category above covers the one below, and so does a policy.
	above := f.id(`INSERT INTO document_categories(company_id,code,name,created_by) VALUES($1,'ABOVE','Above',$2) RETURNING id`, company, system)
	f.exec(`UPDATE document_categories SET parent_id=$2 WHERE id IN (SELECT d.category_id FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=ANY($1))`, []int64{one, two}, above)
	did(b, "/decide", approve(one, two), "Disposal approved")
	did(b, "/holds", url.Values{"name": {"Case"}, "scope": {fmt.Sprintf("CATEGORY:%d", above)}, "reason": {"lawsuit"}}, "The hold is in force")
	require.Equal(t, "PENDING PENDING", state(one)+" "+state(two))
	did(b, "/decide", approve(one), "Under a legal hold")
	require.Contains(t, b.do(http.MethodGet, retentionPage, nil, nil).Body.String(), `<td class="numeric-right">2</td>`, "how many it covers")
	did(b, fmt.Sprintf("/holds/%d/release", f.id(`SELECT id FROM legal_holds WHERE company_id=$1`, company)), url.Values{"reason": {"settled"}}, "The hold was released")
	policy("ABOVE", "CREATION", "10000", above)
	require.Equal(t, "WITHDRAWN WITHDRAWN", state(one)+" "+state(two))

	// Two policies for the same: the one that keeps it longest, whatever its number of days.
	did(b, fmt.Sprintf("/policies/%d/stop", f.id(`SELECT id FROM retention_policies WHERE company_id=$1 AND code='ABOVE'`, company)), nil, "The policy was stopped")
	policy("REPLACED", "SUPERSESSION", "1800", 0)
	f.exec(`UPDATE document_versions SET status='ARCHIVED',superseded_at=NOW()-INTERVAL '1 day' WHERE id=$1`, one)
	night()
	require.NotContains(t, state(one), "PENDING", "replaced yesterday, so kept for years")
	require.NotContains(t, state(two), "PENDING", "not replaced yet, so kept without an end")
	path := func(version int64) string {
		return f.text(`SELECT '/documents/library/'||document_id||'/versions' FROM document_versions WHERE id=$1`, version)
	}
	require.Contains(t, b.do(http.MethodGet, path(two), nil, nil).Body.String(), "what this policy counts from has not happened")

	// A person can say that it goes earlier, knowing it.
	dispose := func(version int64) string {
		return f.text(`SELECT '/documents/control/'||document_id||'/versions/'||id||'/dispose' FROM document_versions WHERE id=$1`, version)
	}
	_, body := b.tell(dispose(one), url.Values{"reason": {"asked to"}})
	require.Contains(t, body, "still to be kept")
	_, body = b.tell(dispose(one), url.Values{"reason": {"asked to"}, "early": {"1"}})
	require.Contains(t, body, "Disposal proposed")
	employee := f.id(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) VALUES($1,$2,'x','x@example.test','2020-01-01') RETURNING id`, company, "E"+f.suffix)
	claim := f.id(`INSERT INTO hr_expense_claims(company_id,employee_id,claim_date,category,description,amount,document_id) SELECT $1,$2,CURRENT_DATE,'TRAVEL','x',1,document_id FROM document_versions WHERE id=$3 RETURNING id`, company, employee, one)
	page := second.do(http.MethodGet, retentionPage, nil, nil).Body.String()
	require.Contains(t, page, "Still kept until")
	require.Contains(t, page, fmt.Sprintf("Expense claim %d", claim))
	_, body = b.tell(dispose(two), url.Values{"reason": {"asked to"}})
	require.Contains(t, body, "still to be kept", "without an end")
	_, body = b.tell(dispose(two), url.Values{"reason": {"asked to"}, "early": {"1"}})
	require.Contains(t, body, "Disposal proposed")
	require.Contains(t, second.do(http.MethodGet, retentionPage, nil, nil).Body.String(), "Kept without an end for now")

	// Somebody brings the document back while its file is being deleted: they wait, and see that it is gone.
	contract := f.id(`SELECT document_id FROM document_versions WHERE id=$1`, one)
	f.exec(`UPDATE document_versions SET status='PUBLISHED' WHERE id=$1`, one)
	f.exec(`UPDATE documents SET status='ARCHIVED' WHERE id=$1`, contract)
	did(second, "/decide", approve(one), "Disposal approved")
	back := make(chan struct{})
	store.missing, store.during = true, func() {
		go func() {
			defer close(back)
			b.tell(fmt.Sprintf("/documents/control/%d/archive", contract), url.Values{"action": {"restore"}})
		}()
		require.Eventually(t, func() bool {
			return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND wait_event_type='Lock' AND query LIKE '%FROM documents WHERE id=%'`) > 0
		}, 10*time.Second, 10*time.Millisecond, "whoever brings it back has to wait")
	}
	night()
	<-back
	require.Equal(t, "DRAFT ARCHIVED true", f.text(`SELECT d.status||' '||v.status||' '||(v.disposed_at IS NOT NULL) FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=$1`, one))
	require.Contains(t, b.do(http.MethodGet, retentionPage, nil, nil).Body.String(), "Its file was not there")
}

// TestWhichPolicyKeepsAVersion: one on the classification and one on the category name as much as each other, so the
// longer one counts; of categories the nearest. One that is added after an approval is heard as well.
func TestWhichPolicyKeepsAVersion(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	f.user("writer", company, writer...)
	f.user("boss", company, append([]string{"documents.admin"}, writer...)...)
	system := f.user("system", company)
	w, b := f.signIn("writer"), f.signIn("boss")
	l := library{f, company}
	store := &watchedStore{}
	worker := documents.NewService(documents.NewRepository(f.pool), store).KeepRetention(system, true)
	document := l.document(w, "Letter", 0)
	version := l.version(w, document)
	f.exec(`UPDATE document_versions SET created_at=NOW()-INTERVAL '400 days' WHERE id=$1`, version)
	category, classification := f.id(`SELECT category_id FROM documents WHERE id=$1`, document), f.id(`SELECT classification_id FROM document_versions WHERE id=$1`, version)
	above := f.id(`INSERT INTO document_categories(company_id,code,name,created_by) VALUES($1,'ABOVE','Above',$2) RETURNING id`, company, system)
	f.exec(`UPDATE document_categories SET parent_id=$2 WHERE id=$1`, category, above)
	policy := func(code string, days, category, classification int64) {
		t.Helper()
		_, body := b.tell(retentionPage+"/policies", url.Values{"code": {code}, "name": {code}, "trigger": {"CREATION"}, "days": {fmt.Sprint(days)}, "category_id": {fmt.Sprint(category)}, "classification_id": {fmt.Sprint(classification)}})
		require.Contains(t, body, "The policy was added")
	}
	keeps := func() string {
		return f.text(`SELECT STRING_AGG(p.code,',') FROM document_retention r JOIN retention_policies p ON p.id=r.policy_id WHERE r.document_version_id=$1`, version)
	}
	stop := func(code string) {
		b.tell(fmt.Sprintf("%s/policies/%d/stop", retentionPage, f.id(`SELECT id FROM retention_policies WHERE company_id=$1 AND code=$2`, company, code)), nil)
	}
	policy("LETTERS", 365, category, 0)
	require.Equal(t, "LETTERS", keeps())
	policy("SECRET", 3650, 0, classification)
	require.Equal(t, "SECRET", keeps())
	policy("ROOT", 9999, above, 0)
	require.Equal(t, "SECRET", keeps(), "the nearest category says 365 days, so the one above it does not count")
	stop("LETTERS")
	require.Equal(t, "ROOT", keeps())
	policy("BOTH", 10, category, classification)
	require.Equal(t, "BOTH", keeps(), "names both")

	// Due by that, and approved; the same day somebody finds that it has to stay.
	require.NoError(t, worker.ProcessRetentionAndDispositions(t.Context()))
	request := f.text(`SELECT id::text FROM disposition_requests WHERE document_version_id=$1`, version)
	_, body := b.tell(retentionPage+"/decide", url.Values{"decision": {"approve"}, "request_id": {request}})
	require.Contains(t, body, "Disposal approved")
	stop("BOTH")
	require.Contains(t, b.do(http.MethodGet, retentionPage, nil, nil).Body.String(), "Still kept until")
	require.NoError(t, worker.ProcessRetentionAndDispositions(t.Context()))
	require.Empty(t, store.deleted)
	require.Equal(t, "PENDING", f.text(`SELECT status FROM disposition_requests WHERE id=$1::bigint`, request))
	require.Contains(t, b.do(http.MethodGet, retentionPage, nil, nil).Body.String(), "keeps it since the approval; decide again")

	// They know now, and it goes all the same.
	_, body = b.tell(retentionPage+"/decide", url.Values{"decision": {"approve"}, "request_id": {request}})
	require.Contains(t, body, "Disposal approved")
	require.NoError(t, worker.ProcessRetentionAndDispositions(t.Context()))
	require.Equal(t, "EXECUTED", f.text(`SELECT status FROM disposition_requests WHERE id=$1::bigint`, request))
	require.Len(t, store.deleted, 1)
}
