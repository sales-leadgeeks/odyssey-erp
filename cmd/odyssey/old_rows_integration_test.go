//go:build integration

package main

import (
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// TestOldRowsGo after their time, but not the keys that keep documents from happening twice, nor news that waits.
func TestOldRowsGo(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	ctx := t.Context()
	form := func(mark string) error {
		r := httptest.NewRequest("POST", "/x", nil)
		r.PostForm = url.Values{"once": {mark + f.suffix}}
		return shared.FirstTime(shared.OnceOnly(r, "suite"), f.pool)
	}
	document := func(key string) error {
		return shared.NewIdempotencyStore(f.pool).CheckAndInsert(ctx, key+f.suffix, "INVENTORY")
	}
	require.NoError(t, form("old"))
	require.NoError(t, document("old"))
	repo := connectors.NewRepository(f.pool)
	connection := f.id(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'payment','midtrans','suite','x','healthy') RETURNING id`, company)
	notice := func(name string, understood bool) {
		inbox, err := repo.InsertInboxEvent(ctx, connectors.InboxEventInput{CompanyID: company, ConnectionID: connection, ProviderEventID: name, RawPayload: []byte(`{"name":"Melati"}`)})
		require.NoError(t, err)
		if understood {
			require.NoError(t, repo.ApplyWebhook(ctx, inbox, []*connectors.CanonicalEvent{{EventType: "suite.told", EventTime: time.Now(), CorrelationID: name, CausationID: name, Payload: []byte(`{"name":"Melati"}`)}}))
		}
	}
	notice("old", true)
	notice("waits", false)
	f.exec(`UPDATE idempotency_keys SET created_at=NOW()-INTERVAL '31 days' WHERE key LIKE '%'||$1 OR module='FORM'`, f.suffix)
	f.exec(`UPDATE connector_inbox_events SET created_at=NOW()-INTERVAL '91 days',processed_at=processed_at-INTERVAL '91 days' WHERE company_id=$1`, company)
	f.exec(`UPDATE connector_canonical_events SET created_at=NOW()-INTERVAL '91 days' WHERE company_id=$1`, company)
	require.NoError(t, form("new"))
	notice("new", true)
	for name, hours := range map[string]int{"old": 25, "new": 23} {
		f.exec(`INSERT INTO data_imports(company_id,kind,file_name,content,uploaded_by,uploaded_at) SELECT $1,'units',$2,'x',MIN(id),NOW()-$3*INTERVAL '1 hour' FROM users`, company, name, hours)
	}
	f.exec(`INSERT INTO data_imports(company_id,kind,file_name,uploaded_by,uploaded_at,taken_at,rows_new,rows_changed,rows_same) SELECT $1,'units','taken',MIN(id),NOW()-INTERVAL '99 days',NOW()-INTERVAL '99 days',1,0,0 FROM users`, company)

	for range 2 {
		require.NoError(t, jobs.HandleOldRows(slog.New(slog.DiscardHandler), f.pool)(ctx, nil))
	}
	require.ErrorIs(t, form("new"), shared.ErrSentTwice)
	require.NoError(t, form("old"), "nobody sends it again, and its key is gone")
	require.ErrorIs(t, document("old"), shared.ErrIdempotencyConflict)
	names := func(table, payload, name string) string {
		return f.text(fmt.Sprintf(`SELECT COALESCE(STRING_AGG(%[3]s||' '||COALESCE(%[2]s->>'name','-'),', ' ORDER BY %[3]s),'') FROM %[1]s WHERE company_id=$1`, table, payload, name), company)
	}
	require.Equal(t, "new Melati, old -, waits Melati", names("connector_inbox_events", "raw_payload", "provider_event_id"))
	require.Equal(t, "new Melati, old -", names("connector_canonical_events", "payload", "correlation_id"))
	require.Equal(t, "new, taken", f.text(`SELECT STRING_AGG(file_name,', ' ORDER BY file_name) FROM data_imports WHERE company_id=$1`, company), "a file that nobody took over")
}
