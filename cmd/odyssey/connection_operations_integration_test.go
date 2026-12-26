//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/whatsapp"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// messenger stands in for WhatsApp, and for anything else that is only asked whether it works.
type messenger struct {
	down  bool
	takes string // the token
	asked int    // whether it works
	sent  int
}

func (m *messenger) RoundTrip(req *http.Request) (*http.Response, error) {
	status, answer := http.StatusOK, map[string]any{"id": "x"}
	switch {
	case m.down:
		status, answer = http.StatusBadRequest, map[string]any{"error": "we are closed"}
	case req.Header.Get("Authorization") != "Bearer "+m.takes && req.Header.Get("X-Shopify-Access-Token") != m.takes:
		status, answer = http.StatusUnauthorized, map[string]any{"error": "who are you"}
	case req.Method == http.MethodPost:
		m.sent++
		answer = map[string]any{"messages": []any{map[string]any{"id": fmt.Sprint("wamid.", m.sent)}}}
	}
	if req.Method == http.MethodGet {
		m.asked++
	}
	body, err := json.Marshal(answer)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, err
}

// told is what the worker would tell people.
type told []string

func (a *told) AlertUnmatchedPayment(context.Context, connectors.PaymentReconciliationIssue) error {
	return nil
}

func (a *told) AlertConnectorDeadLetter(_ context.Context, first connectors.ConnectorDeadLetter, others int) error {
	*a = append(*a, fmt.Sprint("letter ", first.CorrelationID, " ", others))
	return nil
}

func (a *told) ConnectionFails(_ context.Context, conn connectors.Connection, _ time.Time, _ string) error {
	*a = append(*a, "fails "+conn.Name)
	return nil
}

func (a *told) EventsParked(_ context.Context, _, events, _ int64, eventType string) error {
	*a = append(*a, fmt.Sprint("parked ", eventType, " ", events))
	return nil
}

// TestAConnectionCanBeLookedAfter: what stops is seen, told once, and restarted, by those who may.
func TestAConnectionCanBeLookedAfter(t *testing.T) {
	provider := &messenger{takes: "good"}
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: provider} }
	t.Cleanup(func() { providerClient = client })
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	elsewhere, _, _ := f.company("B")
	f.user("boss", company, shared.PermOrgEdit, shared.PermOrgView)
	f.user("reader", company, shared.PermOrgView)
	f.user("stranger", elsewhere, shared.PermOrgEdit, shared.PermOrgView)
	boss, reader, stranger := f.signIn("boss"), f.signIn("reader"), f.signIn("stranger")
	const list = "/settings/integrations"
	secret := func(token string) string {
		return `{"access_token":"` + token + `","phone_number_id":"62","app_secret":"s"}`
	}
	boss.tell(list, url.Values{"provider": {"whatsapp"}, "name": {"Kabar"}, "secret": {secret("good")}})
	connection := f.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, company)
	page := fmt.Sprintf("%s/%d", list, connection)
	show := func(c *sweepClient, path string) string {
		w := c.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	say := func(path string, form url.Values) string {
		t.Helper()
		boss.quiet()
		_, said := boss.tell(path, form)
		return said
	}
	state := func() string {
		return f.text(`SELECT status||' '||CASE WHEN failing_since IS NULL THEN 'fine' ELSE 'failing' END FROM connector_connections WHERE id=$1`, connection)
	}
	require.Contains(t, show(boss, list), page)

	// Another secret has to work, unless somebody says otherwise.
	require.Contains(t, say(page+"/test", nil), "This connection works")
	require.Equal(t, "disabled fine", state(), "it was only asked")
	say(page+"/status", url.Values{"status": {"healthy"}, "back": {"detail"}})
	require.Equal(t, "healthy fine", state())
	before := f.text(`SELECT secret_ref FROM connector_connections WHERE id=$1`, connection)
	said := say(page+"/secret", url.Values{"secret": {secret("wrong-token")}})
	require.Contains(t, said, "This secret was not stored")
	require.Contains(t, said, "who are you")
	require.NotContains(t, said, "wrong-token")
	require.Equal(t, before, f.text(`SELECT secret_ref FROM connector_connections WHERE id=$1`, connection))
	require.Equal(t, "healthy fine", state())
	require.Contains(t, say(page+"/secret", url.Values{"secret": {secret("wrong-token")}, "anyway": {"on"}}), "the provider does not take it yet")
	require.Equal(t, "action_required failing", state())
	provider.takes = "better"
	require.Contains(t, say(page+"/secret", url.Values{"secret": {secret("better")}}), "the provider takes it")
	require.Equal(t, "healthy fine", state())
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='connection' AND action='secret' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(connection), company))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND (meta::text LIKE '%wrong-token%' OR meta::text LIKE '%better%')`, company))

	// The worker.
	vault, err := shared.NewVault()
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	registry := connectors.NewRegistry()
	registry.Register("whatsapp", whatsapp.NewAdapter(logger, vault, connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false)}))
	repo := connectors.NewRepository(f.pool)
	sender := connectors.NewOutboxWorker(repo, registry, connectors.WithOutboxWorkerLogger(logger))
	alerts := &told{}
	operations := connectors.NewOperations(f.pool, connectors.NewService(repo, vault, registry), logger)
	caretaker := connectors.NewCaretaker(operations, connectors.NewPaymentReconciliationService(repo, registry, logger, nil, alerts), alerts)
	look := func() told {
		t.Helper()
		*alerts = nil
		_, err := caretaker.AuditDeadLetters(t.Context(), 100)
		require.NoError(t, err)
		return *alerts
	}
	look() // what others have left behind
	work := func(times int) {
		t.Helper()
		for range times {
			f.exec(`UPDATE connector_outbox_commands SET next_attempt=NOW()-INTERVAL '1 second' WHERE connection_id=$1`, connection)
			require.NoError(t, sender.ProcessPending(t.Context(), 100))
		}
	}
	command := func(kind, reference string) int64 {
		id, err := repo.EnqueueOutboxCommand(t.Context(), connectors.OutboxEnqueueInput{CompanyID: company, ConnectionID: connection, CommandType: kind, CorrelationID: reference, Payload: []byte(`{"to":"62","content":"halo"}`)})
		require.NoError(t, err)
		return id
	}
	how := func(id int64) string {
		return f.text(`SELECT o.state||' '||o.attempts||' '||CASE WHEN d.id IS NULL THEN 'no letter' WHEN d.replayed_at IS NULL THEN 'open' ELSE 'closed' END FROM connector_outbox_commands o LEFT JOIN connector_dead_letter_events d ON d.command_id=o.id WHERE o.id=$1`, id)
	}

	// What the provider answers is kept, and why it did not do something.
	first := command("messaging.send", "first")
	work(1)
	require.Equal(t, "completed 1 no letter", how(first))
	require.Contains(t, show(reader, page), "wamid.1")
	provider.down = true
	second, third := command("messaging.send", "second"), command("messaging.send", "third")
	work(1)
	require.Equal(t, "pending 1 no letter", how(second))
	require.Contains(t, show(reader, page), "we are closed")
	require.Empty(t, look())
	work(4)
	require.Equal(t, "dead_letter 5 open", how(second))
	letters := look()
	require.Len(t, letters, 1)
	require.Regexp(t, "^letter (second|third) 1$", letters[0], "the two together")
	require.Empty(t, look(), "once")
	again, end := fmt.Sprintf("%s/commands/%d/repeat", page, second), fmt.Sprintf("%s/commands/%d/close", page, third)
	require.Contains(t, show(boss, page), again)
	require.NotContains(t, show(reader, page), again)
	for _, path := range []string{again, end, page + "/secret", page + "/test", page + "/mappings", page + "/status"} {
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path, nil, nil).Code, path)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, nil, nil).Code, path)
	}
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, "dead_letter 5 open", how(third))
	provider.down = false
	require.Contains(t, say(again, nil), "It is sent again within a minute")
	require.Contains(t, say(again, nil), "nothing was done")
	require.Contains(t, say(end, nil), "Closed")
	work(1)
	require.Equal(t, "completed 1 closed", how(second))
	require.Equal(t, "failed 5 closed", how(third))

	// The program stopped while it sent the last time, or before it said that it could not.
	stopped, silent := command("messaging.send", "stopped"), command("messaging.send", "silent")
	f.exec(`UPDATE connector_outbox_commands SET state='processing',attempts=5 WHERE id=$1`, stopped)
	f.exec(`UPDATE connector_outbox_commands SET state='dead_letter',attempts=5,last_error='not reachable' WHERE id=$1`, silent)
	work(1)
	require.Equal(t, "dead_letter 5 open", how(stopped))
	require.Equal(t, "dead_letter 5 open", how(silent))
	require.Contains(t, show(boss, page), "it is not known whether the provider did it")
	require.Len(t, look(), 1)

	// Another refund may have been made since, so this one is not simply sent again.
	refund := command("payment.refund", "refund")
	f.exec(`UPDATE connector_outbox_commands SET state='dead_letter',attempts=5 WHERE id=$1`, refund)
	work(1)
	require.Contains(t, show(boss, page), "See the payment")
	require.Contains(t, say(fmt.Sprintf("%s/commands/%d/repeat", page, refund), nil), "nothing was done")
	require.Equal(t, "dead_letter 5 open", how(refund))
	look()

	// Every hour the provider is asked. Once is not enough to stop payments.
	later := func(interval string) {
		f.exec(`UPDATE connector_connections SET checked_at=checked_at-$2::interval WHERE id=$1`, connection, interval)
	}
	provider.asked = 0
	require.Empty(t, look())
	require.Zero(t, provider.asked, "not yet")
	provider.down = true
	later("61 minutes")
	require.Empty(t, look())
	require.Equal(t, "healthy failing", state())
	require.Empty(t, look())
	require.Equal(t, 1, provider.asked)
	later("5 minutes")
	require.Equal(t, told{"fails Kabar"}, look())
	require.Equal(t, "action_required failing", state())
	require.Contains(t, show(reader, page), "Does not work")
	later("5 minutes")
	require.Empty(t, look())
	require.Equal(t, 2, provider.asked)
	provider.down = false
	later("61 minutes")
	require.Empty(t, look())
	require.Equal(t, "healthy fine", state())
	say(page+"/status", url.Values{"status": {"disabled"}, "back": {"detail"}})
	later("61 minutes")
	provider.asked = 0
	look()
	require.Zero(t, provider.asked)
	require.Equal(t, "disabled fine", state())

	// News that another module could not handle.
	news := outbox.NewRepository(f.pool)
	modules := outbox.NewDispatcher(f.pool, news, logger)
	refuses := true
	modules.Register("suite.told", func(context.Context, outbox.Event) error {
		if refuses {
			return fmt.Errorf("nobody listens: %w", outbox.ErrPermanent)
		}
		return nil
	})
	event := func(company int64, kind, of string) int64 {
		return f.id(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload) VALUES($1,gen_random_uuid(),$2,$3,7,'{}') RETURNING id`, company, kind, of)
	}
	one, two := event(company, "suite.told", "suite"), event(company, "suite.told", "suite")
	f.exec(`UPDATE outbox_events SET publish_attempts=10,last_error='x' WHERE id=$1`, event(company, "payment.captured", "PaymentIntent"))
	f.exec(`UPDATE outbox_events SET next_attempt_at=NOW()+INTERVAL '1 hour' WHERE published_at IS NULL AND publish_attempts<10 AND id<>ALL(ARRAY[$1::bigint,$2::bigint])`, one, two)
	require.NoError(t, modules.ProcessPending(t.Context(), 10))
	require.Contains(t, show(reader, list), "nobody listens")
	require.NotContains(t, show(reader, list), "payment.captured", "it has a page of its own")
	require.NotContains(t, show(stranger, list), "nobody listens")
	require.Equal(t, told{"parked suite.told 2"}, look())
	require.Empty(t, look())
	again, end = fmt.Sprintf("%s/events/%d/repeat", list, one), fmt.Sprintf("%s/events/%d/close", list, two)
	for _, path := range []string{again, end} {
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path, nil, nil).Code)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, nil, nil).Code)
	}
	refuses = false
	require.Contains(t, say(again, nil), "It is tried again within a minute")
	require.Contains(t, say(end, nil), "Closed")
	require.NoError(t, modules.ProcessPending(t.Context(), 10))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM outbox_events WHERE id=ANY(ARRAY[$1::bigint,$2::bigint]) AND published_at IS NOT NULL`, one, two))
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='outbox_event' AND company_id=$1`, company))

	// Down and up again.
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000253_connection_operations." + step + ".sql")
		require.NoError(t, err)
		f.exec(string(migration))
	}
}

// TestRecordsHaveNumbersAtAMarketplace says which, for records of the company.
func TestRecordsHaveNumbersAtAMarketplace(t *testing.T) {
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: &messenger{takes: "good"}} }
	t.Cleanup(func() { providerClient = client })
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	elsewhere, _, _ := f.company("B")
	f.user("boss", company, shared.PermOrgEdit, shared.PermOrgView)
	boss := f.signIn("boss")
	boss.tell("/settings/integrations", url.Values{"provider": {"shopify"}, "name": {"Toko"}, "secret": {`{"shop_url":"https://toko.myshopify.com","access_token":"good","webhook_secret":"s"}`}})
	connection := f.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, company)
	page := fmt.Sprintf("/settings/integrations/%d", connection)
	product, theirs := f.product(company, "P"), f.product(elsewhere, "Q")
	code := func(id int64) string { return f.text(`SELECT sku FROM products WHERE id=$1`, id) }
	add := func(kind, code, remote string) string {
		boss.quiet()
		_, said := boss.tell(page+"/mappings", url.Values{"kind": {kind}, "code": {code}, "remote": {remote}})
		return said
	}
	require.Contains(t, add("product", code(product), "4711"), "Mapped")
	require.Contains(t, add("product", code(product), "4712"), "is mapped already")
	require.Contains(t, add("product", code(theirs), "4712"), "was not found")
	require.Contains(t, add("sales_order", "1", "4712"), "Enter the kind")
	require.Contains(t, add("product", "", "4712"), "Enter the kind")
	require.EqualValues(t, product, f.id(`SELECT local_entity_id FROM connector_object_mappings WHERE connection_id=$1 AND remote_entity_type='product' AND remote_entity_id='4711'`, connection))
	order := f.id(`INSERT INTO connector_object_mappings(company_id,connection_id,local_entity_type,local_entity_id,remote_entity_type,remote_entity_id) VALUES($1,$2,'sales_order',1,'order','99') RETURNING id`, company, connection)
	mapping := f.id(`SELECT id FROM connector_object_mappings WHERE connection_id=$1 AND remote_entity_id='4711'`, connection)
	require.Contains(t, boss.do(http.MethodGet, page+"?q=4711", nil, nil).Body.String(), code(product))
	require.NotContains(t, boss.do(http.MethodGet, page+"?q=99", nil, nil).Body.String(), code(product))
	boss.quiet()
	_, said := boss.tell(fmt.Sprintf("%s/mappings/%d/remove", page, order), nil)
	require.Contains(t, said, "nothing was done", "the order would come twice")
	boss.quiet()
	_, said = boss.tell(fmt.Sprintf("%s/mappings/%d/remove", page, mapping), nil)
	require.Contains(t, said, "The mapping was removed")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM connector_object_mappings WHERE connection_id=$1`, connection))
}
