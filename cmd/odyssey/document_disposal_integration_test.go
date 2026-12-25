//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	deleted []string
}

func (s *watchedStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return io.ErrUnexpectedEOF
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
		did := func(c *sweepClient, path string, form url.Values, says string) {
			t.Helper()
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
			return "/requests/" + f.text(`SELECT MAX(id)::text FROM disposition_requests WHERE document_version_id=$1`, version) + "/decide"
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
		f.exec(`UPDATE document_retention SET kept_until=CURRENT_DATE WHERE document_version_id=$1`, draft)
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
		require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, retentionPage+request(old), url.Values{"decision": {"approve"}}, nil).Code)
		did(second, request(old), url.Values{"decision": {"approve"}}, "Disposal approved")

		// A hold that comes before the night still wins, and a store that fails is tried again.
		did(b, "/holds", url.Values{"name": {"Audit"}, "scope": {"COMPANY"}, "reason": {"audit"}}, "The hold is in force")
		night()
		require.Equal(t, "APPROVED", requests(old))
		require.Empty(t, store.deleted)
		require.Contains(t, b.do(http.MethodGet, retentionPage, nil, nil).Body.String(), "On hold")
		did(b, fmt.Sprintf("/holds/%d/release", f.id(`SELECT id FROM legal_holds WHERE company_id=$1 AND name='Audit'`, company)), url.Values{"reason": {"done"}}, "The hold was released")
		store.broken = true
		require.Error(t, worker.ProcessRetentionAndDispositions(t.Context()))
		require.Equal(t, "APPROVED", requests(old))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, old), "nothing has changed")
		store.broken = false
		night()
		night()
		key := f.text(`SELECT b.storage_key FROM storage_blobs b JOIN document_versions v ON v.blob_id=b.id WHERE v.id=$1`, old)
		require.Equal(t, []string{key}, store.deleted)
		require.Equal(t, "EXECUTED", requests(old))
		require.Equal(t, "ARCHIVED true true true", f.text(`SELECT v.status||' '||(v.disposed_at IS NOT NULL)||' '||(q.execution_evidence->>'sha256'=b.checksum_sha256)||' '||(q.executed_by=$2) FROM document_versions v JOIN disposition_requests q ON q.id=v.disposition_request_id JOIN storage_blobs b ON b.id=v.blob_id WHERE v.id=$1`, old, system))
		require.Zero(t, f.id(`SELECT COUNT(*) FROM doc_search_indices WHERE document_version_id=$1`, old))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='documents.disposed' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(contract), company))
		gone := b.do(http.MethodGet, fmt.Sprintf("/documents/library/%d/versions/%d/download", contract, old), nil, nil)
		require.Equal(t, http.StatusGone, gone.Code)
		require.Contains(t, gone.Body.String(), "disposed of")
		_, body = second.tell(dispose, url.Values{"reason": {"again"}})
		require.Contains(t, body, "has been disposed of")

		// Stopping a policy withdraws what it proposed. The versions fall to the general one.
		require.True(t, strings.HasSuffix(requests(draft), "PENDING"))
		stop := fmt.Sprintf("/policies/%d/stop", f.id(`SELECT id FROM retention_policies WHERE company_id=$1 AND code='CTR'`, company))
		f.exec(`UPDATE document_retention SET kept_until=NULL WHERE document_version_id=$1`, draft)
		did(b, stop, nil, "The policy was stopped")
		require.True(t, strings.HasSuffix(requests(draft), "WITHDRAWN"), requests(draft))
		require.Equal(t, "ALL", f.text(`SELECT STRING_AGG(p.code,',') FROM document_retention r JOIN retention_policies p ON p.id=r.policy_id WHERE r.document_version_id=$1`, draft))

		// Approved and then brought back into use: it stays.
		f.exec(`UPDATE document_versions SET created_at=NOW()-INTERVAL '4000 days' WHERE id=$1`, kept)
		night()
		did(second, request(kept), url.Values{"decision": {"approve"}}, "Disposal approved")
		f.exec(`UPDATE document_versions SET status='PUBLISHED' WHERE id=$1`, kept)
		night()
		require.Equal(t, "WITHDRAWN", requests(kept))
		require.Len(t, store.deleted, 1)
		require.NotZero(t, boss)
	})
}
