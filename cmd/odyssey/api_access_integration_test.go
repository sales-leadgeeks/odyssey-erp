//go:build integration

package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestEveryEventIsAnnounced: what the page offers is what the database announces.
func TestEveryEventIsAnnounced(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	rows, err := f.pool.Query(t.Context(), `SELECT tgrelid::regclass::text,string_to_array(trim(trailing chr(1) from replace(encode(tgargs,'escape'),'\000',chr(1))),chr(1)) FROM pg_trigger WHERE tgname='announce'`)
	require.NoError(t, err)
	type trigger struct {
		Table string
		Args  []string
	}
	triggers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trigger])
	require.NoError(t, err)
	var announced, offered []string
	for _, x := range triggers {
		verbs := []string{"created", "changed"}
		if strings.HasSuffix(x.Table, "_payments") {
			verbs = []string{"recorded", "reversed", "refunded"}
		}
		if len(x.Args) > 1 {
			verbs = nil
			for _, state := range x.Args[1:] {
				_, verb, _ := strings.Cut(state, "=")
				verbs = append(verbs, verb)
			}
		}
		for _, verb := range verbs {
			announced = append(announced, x.Args[0]+"."+verb)
		}
	}
	for _, event := range apihttp.Events {
		offered = append(offered, event.Type)
	}
	slices.Sort(announced)
	slices.Sort(offered)
	require.Equal(t, offered, announced)
}

// TestOthersAreTold makes a key and webhooks on the page, trades, and looks at what arrives.
func TestOthersAreTold(t *testing.T) {
	const page = apihttp.PagePath
	m := newMoneyAround(t, "ar", "IDR")
	m.rated(16000)
	elsewhere, _, _ := m.httpSuite.company("B")
	_, stranger := m.everything("stranger", elsewhere)
	m.httpSuite.user("reader", m.company, "org.view", "org.edit")
	reader := m.signIn("reader")
	show := func() string { return m.clerk.do(http.MethodGet, page, nil, nil).Body.String() }
	post := func(c *sweepClient, path string, form url.Values) (int, string) {
		c.quiet()
		w := c.do(http.MethodPost, page+path, form, nil)
		if w.Code == http.StatusSeeOther {
			w = c.do(http.MethodGet, page, nil, nil)
		}
		return w.Code, w.Body.String()
	}
	program := func(key, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", body)
		w := httptest.NewRecorder()
		m.router.ServeHTTP(w, r)
		return w
	}

	// A key does what was ticked, until somebody revokes it. It is shown once.
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, page+"/keys", url.Values{"name": {"x"}, "scope": {"api.read"}}, nil).Code)
	for want, form := range map[string]url.Values{
		"Enter a name for the key": {"name": {" "}, "scope": {"api.read"}}, "Choose what this key may do": {"name": {"Toko"}}, "is over": {"name": {"Toko"}, "scope": {"api.read"}, "expires": {"2020-01-01"}},
	} {
		code, said := post(m.clerk, "/keys", form)
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Contains(t, said, want)
	}
	code, said := post(m.clerk, "/keys", url.Values{"name": {"Toko"}, "scope": {"everything"}})
	require.Equal(t, http.StatusUnprocessableEntity, code, said)
	form := url.Values{"name": {"Toko"}, "scope": {"projects.write", "projects.read"}, "expires": {time.Now().AddDate(0, 0, 1).Format(time.DateOnly)}, "once": {"a"}}
	_, said = post(m.clerk, "/keys", form)
	key := regexp.MustCompile(`odk_[0-9a-f]{64}`).FindString(said)
	require.NotEmpty(t, key)
	_, said = post(m.clerk, "/keys", form)
	require.Contains(t, said, "has been recorded already", "the page was sent again")
	require.NotContains(t, show(), "odk_")
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM api_keys WHERE company_id=$1`, m.company))
	require.Contains(t, show(), "Never")
	require.Equal(t, http.StatusOK, program(key, http.MethodGet, "/api/v2/projects", "").Code)
	require.Equal(t, http.StatusForbidden, program(key, http.MethodGet, "/api/v2/webhooks", "").Code)
	require.NotContains(t, show(), "Belum pernah / Never", "it was used")

	// The address is told of invoices and projects of this company.
	var got []string
	var secret string
	angry := false
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if angry {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		require.True(t, apihttp.VerifyWebhookSignature(secret, body, r.Header.Get("X-Odyssey-Timestamp"), r.Header.Get("X-Odyssey-Signature")))
		var event struct {
			Type      string         `json:"event_type"`
			Company   int64          `json:"company_id"`
			Aggregate map[string]any `json:"aggregate"`
		}
		require.NoError(t, json.Unmarshal(body, &event))
		customer, _ := event.Aggregate["customer"].(map[string]any)
		got = append(got, fmt.Sprint(event.Type, " ", event.Company == m.company, " ", event.Aggregate["number"], " ", event.Aggregate["total"], " ", customer["name"]))
	}))
	defer receiver.Close()
	vault, err := shared.NewVault()
	require.NoError(t, err)
	worker := apihttp.NewHandler(m.pool, vault, []byte(os.Getenv("SESSION_SECRET")))
	deliver := func() []string {
		t.Helper()
		got = nil
		_, err := worker.DeliverDue(t.Context(), receiver.Client(), 100)
		require.NoError(t, err)
		return got
	}
	for want, form := range map[string]url.Values{
		"begins with https://": {"endpoint": {"http://x.example"}, "event": {"invoice.posted"}}, "Choose the events": {"endpoint": {"https://x.example"}}, "Choose an event that exists": {"endpoint": {"https://x.example"}, "event": {"invoice.posted", "nothing"}},
	} {
		code, said := post(m.clerk, "/webhooks", form)
		require.Equal(t, http.StatusUnprocessableEntity, code)
		require.Contains(t, said, want)
	}
	_, said = post(m.clerk, "/webhooks", url.Values{"endpoint": {receiver.URL}, "event": {"invoice.posted", "invoice.paid", "payment.recorded", "project.created"}, "once": {"b"}})
	secret = regexp.MustCompile(`whsec_[0-9a-f]{48}`).FindString(said)
	require.NotEmpty(t, secret)
	require.NotContains(t, show(), "whsec_")
	require.NotContains(t, m.text(`SELECT STRING_AGG(secret_ciphertext||secret_hash,'') FROM webhook_subscriptions WHERE company_id=$1`, m.company), secret)
	_, _ = post(stranger, "/webhooks", url.Values{"endpoint": {receiver.URL + "/theirs"}, "event": {"invoice.posted"}})

	invoice := m.post("250000", 0)
	number := m.text(`SELECT number FROM ar_invoices WHERE id=$1`, invoice)
	require.Equal(t, []string{"invoice.posted true " + number + " 250000 Pelanggan FM"}, deliver())
	require.Empty(t, deliver(), "once")
	m.paid(invoice, "250000", "250000")
	arrived := deliver()
	require.Len(t, arrived, 2)
	require.True(t, slices.ContainsFunc(arrived, func(s string) bool { return strings.HasPrefix(s, "payment.recorded") }) && slices.ContainsFunc(arrived, func(s string) bool { return strings.HasPrefix(s, "invoice.paid") }), arrived)
	require.Equal(t, http.StatusCreated, program(key, http.MethodPost, "/api/v2/projects", `{"code":"P1","name":"Gudang"}`).Code)
	require.Len(t, deliver(), 1)
	// What is rolled back has not happened.
	require.Error(t, pgx.BeginFunc(t.Context(), m.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `INSERT INTO projects(company_id,code,name,created_by) VALUES($1,'P2','x',$2)`, m.company, m.user); err != nil {
			return err
		}
		return fmt.Errorf("no")
	}))
	require.Empty(t, deliver())

	// Paused, it hears nothing, and what waits stays. A test shows that it answers.
	hook := m.text(`SELECT id::text FROM webhook_subscriptions WHERE company_id=$1 AND event_type='invoice.posted'`, m.company)
	for _, who := range []*sweepClient{reader, stranger} {
		want := map[*sweepClient]int{reader: http.StatusForbidden, stranger: http.StatusNotFound}[who]
		for _, action := range []string{"/pause", "/resume", "/test", "/remove"} {
			require.Equal(t, want, who.do(http.MethodPost, page+"/webhooks/"+hook+action, nil, nil).Code, action)
		}
	}
	_, said = post(m.clerk, "/webhooks/"+hook+"/test", nil)
	require.Contains(t, said, "A test is sent within a minute")
	require.Len(t, deliver(), 1)
	_, _ = post(m.clerk, "/webhooks/"+hook+"/test", nil)
	_, said = post(m.clerk, "/webhooks/"+hook+"/pause", nil)
	require.Contains(t, said, "The webhook is paused")
	require.Empty(t, deliver())
	m.post("1000", 0)
	_, _ = post(m.clerk, "/webhooks/"+hook+"/resume", nil)
	require.Equal(t, []string{"webhook.test true <nil> <nil> <nil>"}, deliver(), "the invoice in between was not for it")

	// An address that fails is tried again, given up, and somebody sends it again.
	angry = true
	_, _ = post(m.clerk, "/webhooks/"+hook+"/test", nil)
	for range 9 {
		m.exec(`UPDATE webhook_deliveries SET next_attempt_at=NOW()-INTERVAL '1 minute' WHERE delivered_at IS NULL`)
		deliver()
	}
	require.Equal(t, "8 500 t", m.text(`SELECT attempt_count||' '||response_status||' '||left((dead_lettered_at IS NOT NULL)::text,1) FROM webhook_deliveries WHERE delivered_at IS NULL AND subscription_id=$1::bigint`, hook))
	require.Contains(t, show(), "webhook answered 500")
	failed := m.text(`SELECT id::text FROM webhook_deliveries WHERE dead_lettered_at IS NOT NULL AND subscription_id=$1::bigint`, hook)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, page+"/deliveries/"+failed+"/repeat", nil, nil).Code)
	angry = false
	_, said = post(m.clerk, "/deliveries/"+failed+"/repeat", nil)
	require.Contains(t, said, "It is sent again within a minute")
	require.Len(t, deliver(), 1)
	m.exec(`UPDATE webhook_deliveries SET delivered_at=NOW()-INTERVAL '31 days' WHERE id=$1::bigint`, failed)
	deliver()
	require.Zero(t, m.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE id=$1::bigint`, failed), "it names people, and is of no use any more")

	// A secret that an earlier release sealed with the secret of sessions is sealed with the vault when it is used.
	key256 := sha256.Sum256([]byte(os.Getenv("SESSION_SECRET")))
	block, err := aes.NewCipher(key256[:])
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := make([]byte, gcm.NonceSize())
	m.exec(`UPDATE webhook_subscriptions SET secret_ciphertext=$2 WHERE id=$1::bigint`, hook, hex.EncodeToString(gcm.Seal(nonce, nonce, []byte(secret), nil)))
	for range 2 {
		_, _ = post(m.clerk, "/webhooks/"+hook+"/test", nil)
		require.Len(t, deliver(), 1)
		require.Equal(t, "vault:", m.text(`SELECT left(secret_ciphertext,6) FROM webhook_subscriptions WHERE id=$1::bigint`, hook))
	}

	// Removed and revoked.
	_, said = post(m.clerk, "/webhooks/"+hook+"/remove", nil)
	require.Contains(t, said, "The webhook was removed")
	m.post("1000", 0)
	require.Empty(t, deliver())
	id := m.text(`SELECT id::text FROM api_keys WHERE company_id=$1`, m.company)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, page+"/keys/"+id+"/revoke", nil, nil).Code)
	_, said = post(m.clerk, "/keys/"+id+"/revoke", nil)
	require.Contains(t, said, "The key was revoked")
	require.Equal(t, http.StatusUnauthorized, program(key, http.MethodGet, "/api/v2/projects", "").Code)

	// Down and up again.
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000252_webhook_events." + step + ".sql")
		require.NoError(t, err)
		m.exec(string(migration))
	}
}
