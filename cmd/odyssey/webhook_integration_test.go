//go:build integration

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestAWebhookFailsAlone: one address that is wrong used to stop all that came after it.
func TestAWebhookFailsAlone(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user := f.user("integrator", company, shared.PermProjectsView)
	key := f.id(`INSERT INTO api_keys(company_id,name,key_hash,created_by) VALUES($1,'suite',$2,$3) RETURNING id`, company, apihttp.HashKey("key"+f.suffix), user)
	f.exec(`INSERT INTO api_key_scopes(api_key_id,scope) VALUES($1,'webhooks.write')`, key)
	got := map[string]int{}
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		require.True(t, apihttp.VerifyWebhookSignature("shared", body, r.Header.Get("X-Odyssey-Timestamp"), r.Header.Get("X-Odyssey-Signature")))
		got[r.URL.Path]++
		if r.URL.Path == "/angry" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer receiver.Close()
	subscribe := func(endpoint string) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks", strings.NewReader(fmt.Sprintf(`{"event_type":"project.created","endpoint":%q,"secret":"shared"}`, endpoint)))
		req.Header.Set("X-API-Key", "key"+f.suffix)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", endpoint)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	}
	subscribe(receiver.URL + "/unreadable")
	f.exec(`UPDATE webhook_subscriptions SET secret_ciphertext='of another key' WHERE company_id=$1`, company)
	subscribe("https://127.0.0.1:1/nobody")
	subscribe(receiver.URL + "/angry")
	subscribe(receiver.URL + "/good")
	vault, err := shared.NewVault()
	require.NoError(t, err)
	handler := apihttp.NewHandler(f.pool, vault, []byte(os.Getenv("SESSION_SECRET")))
	f.exec(`UPDATE webhook_deliveries SET delivered_at=NOW() WHERE delivered_at IS NULL`)
	f.exec(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,$2,'Gudang',$3)`, company, "W"+f.suffix, user)
	outcome := func() string {
		return f.text(`SELECT STRING_AGG(SPLIT_PART(s.endpoint,'/',4)||' '||d.attempt_count||' '||CASE WHEN d.delivered_at IS NOT NULL THEN 'delivered' WHEN d.last_error IS NULL THEN 'no reason' ELSE 'waits' END, ', ' ORDER BY s.id) FROM webhook_deliveries d JOIN webhook_subscriptions s ON s.id=d.subscription_id WHERE s.company_id=$1`, company)
	}
	for range 2 { // what failed waits before it is tried again
		_, err := handler.DeliverDue(t.Context(), receiver.Client(), 100)
		require.NoError(t, err)
	}
	require.Equal(t, "unreadable 1 waits, nobody 1 waits, angry 1 waits, good 1 delivered", outcome())
	require.Equal(t, map[string]int{"/angry": 1, "/good": 1}, got)

	// The client of the worker does not reach into its own network.
	f.exec(`UPDATE webhook_deliveries SET next_attempt_at=NOW()-INTERVAL '1 minute',attempt_count=7 WHERE delivered_at IS NULL`)
	f.exec(`UPDATE webhook_subscriptions SET quiet_until=NULL WHERE company_id=$1`, company)
	_, err = handler.DeliverDue(t.Context(), apihttp.WebhookClient(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, got["/angry"])
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE last_error LIKE '%not public%' AND dead_lettered_at > NOW()-INTERVAL '1 minute' AND created_at>$1`, time.Now().Add(-time.Hour)))
}
