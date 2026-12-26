//go:build integration

package main

import (
	"context"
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
				verbs = append(verbs, state[strings.Index(state, "=")+1:])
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
	require.Contains(t, said, "This page was sent twice", "nobody can see the first key any more")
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
	_, said = post(m.clerk, "/webhooks", url.Values{"endpoint": {receiver.URL}, "event": {"invoice.posted", "invoice.paid", "invoice.reopened", "payment.recorded", "project.created"}, "once": {"b"}})
	secret = regexp.MustCompile(`whsec_[0-9a-f]{48}`).FindString(said)
	require.NotEmpty(t, secret)
	require.NotContains(t, show(), "whsec_")
	require.NotContains(t, m.text(`SELECT STRING_AGG(secret_ciphertext||secret_hash,'') FROM webhook_subscriptions WHERE company_id=$1`, m.company), secret)
	_, _ = post(stranger, "/webhooks", url.Values{"endpoint": {receiver.URL + "/theirs"}, "event": {"invoice.posted"}})

	invoice := m.post("250000", 0)
	number := m.text(`SELECT number FROM ar_invoices WHERE id=$1`, invoice)
	require.Equal(t, []string{"invoice.posted true " + number + " 250000 Pelanggan FM"}, deliver())
	require.Empty(t, deliver(), "once")
	payment := m.paid(invoice, "250000", "250000")
	arrived := deliver()
	require.Len(t, arrived, 2)
	require.True(t, slices.ContainsFunc(arrived, func(s string) bool {
		return strings.HasPrefix(s, "payment.recorded") && strings.HasSuffix(s, "Pelanggan FM")
	}) && slices.ContainsFunc(arrived, func(s string) bool { return strings.HasPrefix(s, "invoice.paid") }), arrived)
	// It is not posted again when its payment is reversed: whoever books on that would do so twice.
	require.True(t, m.does(fmt.Sprintf("/finance/ar/payment-reversals/%d", payment), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}))
	require.Equal(t, []string{"invoice.reopened true " + number + " 250000 Pelanggan FM"}, deliver())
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
		m.exec(`UPDATE webhook_subscriptions SET quiet_until=NULL WHERE company_id=$1`, m.company)
		deliver()
	}
	require.Equal(t, "8 500 t", m.text(`SELECT attempt_count||' '||response_status||' '||left((dead_lettered_at IS NOT NULL)::text,1) FROM webhook_deliveries WHERE delivered_at IS NULL AND subscription_id=$1::bigint`, hook))
	require.Contains(t, show(), "webhook answered 500")
	require.Contains(t, show(), "Has not taken anything since")
	angry = false
	require.Empty(t, deliver(), "it is left alone")
	_, _ = post(m.clerk, "/webhooks/"+hook+"/test", nil)
	require.Len(t, deliver(), 1, "somebody wants to know")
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

// TestNobodyWaitsForAWebhook: neither a document, nor another address, nor the rest of the worker.
func TestNobodyWaitsForAWebhook(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user := f.user("maker", company)
	vault, err := shared.NewVault()
	require.NoError(t, err)
	sealed, err := vault.EncryptSecure("s")
	require.NoError(t, err)
	arrived, held, meet := make(chan string, 1000), make(chan struct{}), make(chan struct{})
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- r.URL.Path
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/hangs":
			<-held
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/both":
			select { // one of two waits for the other
			case meet <- struct{}{}:
			case <-meet:
			}
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/slow":
			<-r.Context().Done()
		case strings.Contains(string(body), "BAD"):
			w.WriteHeader(http.StatusUnprocessableEntity)
		case strings.Contains(string(body), "BUSY"):
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer receiver.Close()
	subscribe := func(path, event string) int64 {
		return f.id(`INSERT INTO webhook_subscriptions(company_id,event_type,endpoint,secret_ciphertext,created_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, company, event, receiver.URL+path, "vault:"+sealed, user)
	}
	project := func(code string) {
		f.exec(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,$2,'x',$3)`, company, code, user)
	}
	waiting := func(subscription int64) int64 {
		return f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE subscription_id=$1 AND delivered_at IS NULL AND dead_lettered_at IS NULL`, subscription)
	}
	f.exec(`UPDATE webhook_deliveries SET delivered_at=NOW() WHERE delivered_at IS NULL`)

	// Somebody removes a subscription while a project is made.
	gone := subscribe("/gone", "project.created")
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `DELETE FROM webhook_subscriptions WHERE id=$1`, gone)
	require.NoError(t, err)
	hurry, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = f.pool.Exec(hurry, `INSERT INTO projects(company_id,code,name,created_by) VALUES($1,'DURING','x',$2)`, company, user)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))

	// One address hangs with many events that came first, and another one has a single event.
	hangs := subscribe("/hangs", "project.created")
	for i := range 40 {
		project(fmt.Sprint("H", i))
	}
	good := subscribe("/good", "project.created")
	project("LAST")
	worker := apihttp.NewHandler(f.pool, vault, nil)
	type result struct {
		tried int
		err   error
	}
	over := make(chan result, 1)
	go func() {
		tried, err := worker.DeliverDue(t.Context(), receiver.Client(), 1000)
		over <- result{tried, err}
	}()
	seen := map[string]int{}
	for seen["/good"] == 0 || seen["/hangs"] < 2 {
		select {
		case path := <-arrived:
			seen[path]++
		case <-time.After(20 * time.Second):
			t.Fatal("the good one waits for the other one", seen)
		}
	}
	tried, err := worker.DeliverDue(t.Context(), receiver.Client(), 1000)
	require.NoError(t, err)
	require.Zero(t, tried, "another run is at it")
	close(held)
	first := <-over
	require.NoError(t, first.err)
	require.Equal(t, 3, first.tried, "it hung twice, and was left alone")
	require.Empty(t, arrived)
	require.Zero(t, waiting(good))
	require.EqualValues(t, 41, waiting(hangs))
	tried, err = worker.DeliverDue(t.Context(), receiver.Client(), 1000)
	require.NoError(t, err)
	require.Zero(t, tried, "not yet again")
	// After three days nobody expects it any more, if it still does not answer. After a month it is forgotten.
	run := func() int {
		t.Helper()
		tried, err := worker.DeliverDue(t.Context(), receiver.Client(), 1000)
		require.NoError(t, err)
		for len(arrived) > 0 {
			<-arrived
		}
		return tried
	}
	f.exec(`UPDATE webhook_deliveries SET created_at=NOW()-INTERVAL '4 days' WHERE subscription_id=$1 AND id%2=0 AND delivered_at IS NULL`, hangs)
	old := f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE subscription_id=$1 AND created_at<NOW()-INTERVAL '3 days'`, hangs)
	f.exec(`UPDATE webhook_subscriptions SET failing_since=NOW()-INTERVAL '73 hours',quiet_until=NOW()-INTERVAL '25 hours' WHERE id=$1`, hangs)
	require.LessOrEqual(t, run(), 2)
	require.EqualValues(t, 41, waiting(hangs), "nobody has asked for a day")
	f.exec(`UPDATE webhook_subscriptions SET failing_since=NOW()-INTERVAL '73 hours',quiet_until=NULL WHERE id=$1`, hangs)
	require.LessOrEqual(t, run(), 2)
	require.EqualValues(t, 41-old, waiting(hangs))
	f.exec(`UPDATE webhook_deliveries SET dead_lettered_at=NOW()-INTERVAL '31 days' WHERE dead_lettered_at IS NOT NULL AND subscription_id=$1`, hangs)
	run()
	require.EqualValues(t, 41-old, f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE subscription_id=$1`, hangs))
	f.exec(`DELETE FROM webhook_subscriptions WHERE company_id=$1`, company)

	// Many events of several addresses do not come before the first one of another.
	for _, busy := range []string{"/busy1", "/busy2", "/busy3", "/busy4"} {
		f.exec(`INSERT INTO webhook_deliveries(subscription_id,event_id,payload,next_attempt_at) SELECT $1,gen_random_uuid(),'{}',NOW()-INTERVAL '1 hour' FROM generate_series(1,40)`, subscribe(busy, "suite.busy"))
	}
	good = subscribe("/good", "project.created")
	project("AFTER")
	tried, err = worker.DeliverDue(t.Context(), receiver.Client(), 20)
	require.NoError(t, err)
	require.Equal(t, 20, tried)
	require.Zero(t, waiting(good))
	f.exec(`DELETE FROM webhook_subscriptions WHERE company_id=$1`, company)
	for len(arrived) > 0 {
		<-arrived
	}

	// An address that refuses one of them still gets the others. One that is too busy is left alone.
	picky := subscribe("/picky", "project.created")
	for i := range 10 {
		project(fmt.Sprint("BAD", i))
	}
	project("FINE")
	require.Equal(t, 11, run())
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM webhook_deliveries WHERE subscription_id=$1 AND delivered_at IS NOT NULL AND payload->'aggregate'->>'code'='FINE'`, picky))
	project("BUSY")
	project("BUSY2")
	run()
	project("LATER")
	require.Zero(t, run())

	// Two requests to an address that is given up fail at the same moment.
	both := subscribe("/both", "suite.both")
	for round := range 12 {
		f.exec(`INSERT INTO webhook_deliveries(subscription_id,event_id,payload,next_attempt_at,created_at) SELECT $1,gen_random_uuid(),'{}',NOW()-INTERVAL '1 hour',NOW()-INTERVAL '4 days' FROM generate_series(1,40)`, both)
		f.exec(`UPDATE webhook_subscriptions SET failures=9,failing_since=NOW()-INTERVAL '73 hours',quiet_until=NULL WHERE id=$1`, both)
		require.Equal(t, 2, run(), round)
		require.EqualValues(t, 11, f.id(`SELECT failures FROM webhook_subscriptions WHERE id=$1`, both))
		require.Zero(t, waiting(both))
	}

	// Stopping the worker is not the fault of an address.
	slow := subscribe("/slow", "project.created")
	project("STOPPED")
	stop, stopped := context.WithCancel(t.Context())
	go func() {
		for path := range arrived {
			if path == "/slow" {
				stopped()
				return
			}
		}
	}()
	_, _ = worker.DeliverDue(stop, receiver.Client(), 1000)
	require.Error(t, stop.Err())
	require.Equal(t, "0 0", f.text(`SELECT d.attempt_count||' '||s.failures FROM webhook_deliveries d JOIN webhook_subscriptions s ON s.id=d.subscription_id WHERE s.id=$1`, slow))
	f.exec(`UPDATE webhook_subscriptions SET active=FALSE WHERE id=$1`, slow)
	f.exec(`UPDATE webhook_deliveries SET created_at=NOW()-INTERVAL '31 days' WHERE subscription_id=$1`, slow)
	run()
	require.Zero(t, waiting(slow), "paused for longer than we keep names")

	// What belongs to nobody is told to nobody, and what belongs to all to everybody.
	orders, products := subscribe("/orders", "purchase_order.approved"), subscribe("/products", "product.created")
	supplier := f.id(`INSERT INTO suppliers(code,name) VALUES($1,'Bersama') RETURNING id`, "S"+f.suffix)
	order := f.id(`INSERT INTO pos(number,supplier_id,status,currency) VALUES($1,$2,'DRAFT','IDR') RETURNING id`, "PO"+f.suffix, supplier)
	f.exec(`UPDATE pos SET status='APPROVED' WHERE id=$1`, order)
	require.Zero(t, waiting(orders))
	f.exec(`INSERT INTO products(sku,name,price,unit_id,category_id) SELECT $1,'Bersama',1,MIN(u.id),(SELECT MIN(id) FROM categories) FROM units u`, "SH"+f.suffix)
	require.EqualValues(t, 1, waiting(products))
	// Two changes in one transaction are told in their order.
	changes := subscribe("/changes", "customer.changed")
	customer := f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'x',$2,$3) RETURNING id`, "C"+f.suffix, company, user)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		for _, name := range []string{"earlier", "later"} {
			if _, err := tx.Exec(t.Context(), `UPDATE customers SET name=$2 WHERE id=$1`, customer, name); err != nil {
				return err
			}
		}
		return nil
	}))
	require.Equal(t, "earlier later", f.text(`SELECT STRING_AGG(payload->'aggregate'->>'name',' ' ORDER BY payload->>'occurred_at') FROM webhook_deliveries WHERE subscription_id=$1`, changes))
}

// TestAKeyGivesNoMoreThanItHas, and nobody sends elsewhere what they may not see here.
func TestAKeyGivesNoMoreThanItHas(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	f.user("integrator", company, "api.manage", shared.PermProjectsView)
	who := f.signIn("integrator")
	ask := func(key, method, path, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", body)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		answer := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &answer)
		return w.Code, answer
	}
	made := func(scopes ...string) string {
		w := who.do(http.MethodPost, apihttp.PagePath+"/keys", url.Values{"name": {"Induk"}, "scope": scopes, "expires": {time.Now().Format(time.DateOnly)}}, nil)
		key := regexp.MustCompile(`odk_[0-9a-f]{64}`).FindString(w.Body.String())
		require.NotEmpty(t, key)
		return key
	}
	parent := made("api.manage", "projects.read", "webhooks.write")
	code, _ := ask(parent, http.MethodPost, "/api/v1/keys", `{"name":"more","scopes":["projects.write"]}`)
	require.Equal(t, http.StatusBadRequest, code)
	code, child := ask(parent, http.MethodPost, "/api/v1/keys", `{"name":"child","scopes":["api.manage","projects.read"],"expires_at":"2099-01-01T00:00:00Z"}`)
	require.Equal(t, http.StatusCreated, code, child)
	code, grandchild := ask(child["key"].(string), http.MethodPost, "/api/v1/keys", `{"name":"grandchild","scopes":["projects.read"]}`)
	require.Equal(t, http.StatusCreated, code, grandchild)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(DISTINCT expires_at) FROM api_keys WHERE company_id=$1`, company), "they end together")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM api_keys WHERE company_id=$1 AND expires_at IS NULL`, company))
	last := grandchild["key"].(string)
	code, _ = ask(last, http.MethodGet, "/api/v1/projects", "")
	require.Equal(t, http.StatusOK, code)
	other := made("api.manage")
	code, _ = ask(other, http.MethodPost, fmt.Sprintf("/api/v1/keys/%v/revoke", child["id"]), "")
	require.Equal(t, http.StatusOK, code)
	code, _ = ask(last, http.MethodGet, "/api/v1/projects", "")
	require.Equal(t, http.StatusUnauthorized, code, "it was made by the one that was revoked")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='api_key' AND action='revoke'`, company))

	// One that is being made while its parent is revoked goes with it.
	mother := f.id(`SELECT MAX(id) FROM api_keys WHERE company_id=$1 AND parent_id IS NULL`, company)
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SELECT 1 FROM api_keys WHERE id=$1 FOR SHARE`, mother)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO api_keys(company_id,name,key_hash,created_by,parent_id) SELECT company_id,'late','late'||$2::text,created_by,id FROM api_keys WHERE id=$1`, mother, f.suffix)
	require.NoError(t, err)
	answered := make(chan int, 1)
	go func() {
		answered <- who.do(http.MethodPost, fmt.Sprintf("%s/keys/%d/revoke", apihttp.PagePath, mother), nil, nil).Code
	}()
	f.waitForLock()
	require.NoError(t, tx.Commit(t.Context()))
	require.Equal(t, http.StatusSeeOther, <-answered)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM api_keys WHERE company_id=$1 AND name='late' AND revoked_at IS NULL`, company))

	// The page offers what this person may see, and refuses the rest, also to their keys.
	page := who.do(http.MethodGet, apihttp.PagePath, nil, nil).Body.String()
	require.Contains(t, page, `value="project.created"`)
	require.NotContains(t, page, `value="invoice.posted"`)
	who.quiet()
	w := who.do(http.MethodPost, apihttp.PagePath+"/webhooks", url.Values{"endpoint": {"https://x.example"}, "event": {"invoice.posted"}}, nil)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	require.Contains(t, w.Body.String(), "Only who may see it here")
	for event, want := range map[string]int{"customer.created": http.StatusBadRequest, "project.created": http.StatusCreated} {
		code, answer := ask(parent, http.MethodPost, "/api/v1/webhooks", `{"event_type":"`+event+`","endpoint":"https://x.example","secret":"s"}`)
		require.Equal(t, want, code, answer)
	}
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM webhook_subscriptions WHERE company_id=$1`, company))

	// Only the full profile serves the API, and so the page.
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		g := newHTTPSuiteFor(t, profile)
		at, _, _ := g.company("A")
		_, everything := g.everything("everything", at)
		require.Equal(t, http.StatusNotFound, everything.do(http.MethodGet, apihttp.PagePath, nil, nil).Code, profile)
		require.NotContains(t, everything.do(http.MethodGet, "/profile", nil, nil).Body.String(), apihttp.PagePath, profile)
	}
}
