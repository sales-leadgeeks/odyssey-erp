//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v79/webhook"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtrans"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/stripe"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/online"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// gateways stands in for Stripe and Midtrans: it answers whatever the program sends out.
type gateways struct {
	t        *testing.T
	down     bool
	sessions map[string]map[string]any // Stripe checkout sessions by id
	orders   map[string]map[string]any // Midtrans transactions by order
	intents  map[string]map[string]any // Stripe payments by id
	refunds  []url.Values              // that Stripe was asked for
	keys     []string                  // and the keys that make each of them once
	silent   bool                      // it takes the request for a refund, and the answer is lost
	made     []map[string]any          // refunds of the payment that Stripe is asked about
}

func (g *gateways) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	form, _ := url.ParseQuery(string(body))
	status, answer := http.StatusOK, map[string]any{}
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	switch path := req.Method + " " + req.URL.Host + req.URL.Path; {
	case g.down:
		status, answer = http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "try later"}}
	case path == "GET api.stripe.com/v1/balance":
		answer = map[string]any{"object": "balance"}
	case path == "POST api.stripe.com/v1/checkout/sessions":
		id = fmt.Sprintf("cs_test_%d", len(g.sessions)+1)
		answer = map[string]any{"id": id, "object": "checkout.session", "url": "https://checkout.stripe.test/" + id, "status": "open", "payment_status": "unpaid",
			"currency": form.Get("line_items[0][price_data][currency]"), "amount_total": json.Number(form.Get("line_items[0][price_data][unit_amount]")), "metadata": map[string]any{"odyssey_order_id": form.Get("metadata[odyssey_order_id]")}}
		require.Contains(g.t, form.Get("success_url"), "/pay/done")
		g.sessions[id] = answer
	case strings.HasPrefix(path, "GET api.stripe.com/v1/checkout/sessions/"):
		answer = g.sessions[id]
	case strings.HasPrefix(path, "GET api.stripe.com/v1/payment_intents/"):
		answer = g.intents[id]
	case path == "GET api.stripe.com/v1/refunds":
		answer = map[string]any{"object": "list", "data": g.made, "has_more": false}
	case path == "POST api.stripe.com/v1/refunds":
		g.refunds, g.keys = append(g.refunds, form), append(g.keys, req.Header.Get("Idempotency-Key"))
		if g.silent {
			return nil, errors.New("connection reset by peer")
		}
		answer = map[string]any{"id": "re_1", "object": "refund", "status": "pending"}
	case strings.HasPrefix(path, "POST app.sandbox.midtrans.com/snap/v1/transactions"):
		var order struct {
			Details struct {
				OrderID string `json:"order_id"`
				Amount  int64  `json:"gross_amount"`
			} `json:"transaction_details"`
		}
		require.NoError(g.t, json.Unmarshal(body, &order))
		g.orders[order.Details.OrderID] = map[string]any{"order_id": order.Details.OrderID, "gross_amount": fmt.Sprintf("%d.00", order.Details.Amount)}
		answer = map[string]any{"token": "snap", "redirect_url": "https://app.sandbox.midtrans.com/snap/v3/redirection/" + order.Details.OrderID}
		status = http.StatusCreated
	case strings.HasPrefix(path, "GET api.sandbox.midtrans.com/v2/"):
		answer = g.orders[strings.Split(req.URL.Path, "/")[2]]
		if answer == nil {
			status, answer = http.StatusNotFound, map[string]any{"status_code": "404"}
		}
	default:
		g.t.Errorf("unexpected request %s", path)
	}
	text, err := json.Marshal(answer)
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(text)), Request: req}, err
}

// alertList keeps what people would be told.
type alertList struct{ kinds []string }

func (a *alertList) AlertUnmatchedPayment(_ context.Context, issue connectors.PaymentReconciliationIssue) error {
	a.kinds = append(a.kinds, issue.IssueType)
	return nil
}

func (a *alertList) AlertConnectorDeadLetter(context.Context, connectors.ConnectorDeadLetter, int) error {
	return nil
}

func (a *alertList) of(kind string) (n int) {
	for _, one := range a.kinds {
		if one == kind {
			n++
		}
	}
	return n
}

// TestCustomersPayOnline follows payments from the page of an invoice through the provider
// and the worker into the books, and back.
func TestCustomersPayOnline(t *testing.T) {
	t.Setenv("APP_BASE_URL", "https://erp.example.test")
	gate := &gateways{t: t, sessions: map[string]map[string]any{}, orders: map[string]map[string]any{}, intents: map[string]map[string]any{}}
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: gate} }
	t.Cleanup(func() { providerClient = client })
	f := newHTTPSuiteFor(t, "full")

	company, customer, _ := f.company("A")
	other, _, _ := f.company("B")
	_, c := f.everything("clerk", company)
	stranger, strange := f.everything("stranger", other)
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT ur.role_id,p.id FROM user_roles ur, permissions p WHERE p.name='org.edit' AND ur.user_id IN ($1,(SELECT id FROM users WHERE email=$2)) ON CONFLICT DO NOTHING`, stranger, f.email("clerk"))
	c = f.signIn("clerk")
	system := f.user("system", company)
	ledger := f.controlAccounts()
	difference := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','REVENUE') RETURNING id`, "OG"+f.suffix[8:])
	f.exec(`UPDATE account_mappings SET account_id=$1 WHERE module='FX' AND key IN ('fx.realized.gain','fx.realized.loss')`, difference) // the seed has them
	f.mapping("FX", "fx.realized.gain", difference)
	f.mapping("FX", "fx.realized.loss", difference)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM account_mappings WHERE module='FX' AND account_id=$1`, difference))
	f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) SELECT 'IDR','USD',CURRENT_DATE-n,10000,'MANUAL' FROM generate_series(0,9) n`)

	// What the worker does, with the same parts.
	quiet := slog.New(slog.DiscardHandler)
	vault, err := shared.NewVault()
	require.NoError(t, err)
	options := connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false)}
	registry := connectors.NewRegistry()
	registry.Register("stripe", stripe.NewAdapter(quiet, options))
	registry.Register("midtrans", midtrans.NewAdapter(quiet, vault, options))
	store := connectors.NewRepository(f.pool)
	hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
	taxes := tax.NewService(tax.NewRepository(f.pool), nil)
	receivables := ar.NewService(ar.NewRepository(f.pool))
	receivables.SetAccountingService(hooks)
	receivables.SetFXResolver(fx.Resolver{Repo: fx.NewRepository(f.pool)})
	dispatcher := outbox.NewDispatcher(f.pool, outbox.NewRepository(f.pool), quiet)
	ar.RegisterOutboxHandlers(dispatcher, receivables, system, online.Books(f.pool, hooks, taxes, store, system), quiet)
	f.exec(`UPDATE outbox_events SET published_at=NOW() WHERE published_at IS NULL`) // of other tests
	work := func() {
		t.Helper()
		require.NoError(t, connectors.NewOutboxWorker(store, registry, connectors.WithOutboxWorkerLogger(quiet)).ProcessPending(t.Context(), 100))
		require.NoError(t, dispatcher.ProcessPending(t.Context(), 100))
	}
	lookUp := func() {
		t.Helper()
		f.exec(`UPDATE payment_intents SET updated_at=NOW()-INTERVAL '2 days', looked_up_at=NOW()-INTERVAL '2 days'`) // it is their turn
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, nil).Reconcile(t.Context())
		work()
	}

	connect := func(client *sweepClient, provider, secret string) int64 {
		client.tell("/settings/integrations", url.Values{"provider": {provider}, "name": {provider}, "secret": {secret}})
		id := f.id(`SELECT MAX(id) FROM connector_connections WHERE provider=$1`, provider)
		require.Equal(t, "disabled", f.text(`SELECT status FROM connector_connections WHERE id=$1`, id))
		client.tell(fmt.Sprintf("/settings/integrations/%d/status", id), url.Values{"status": {"healthy"}})
		require.Equal(t, "healthy", f.text(`SELECT status||COALESCE(last_error,'') FROM connector_connections WHERE id=$1`, id))
		return id
	}
	cards := connect(c, "stripe", `{"api_key":"sk_test_`+strings.Repeat("x", 200)+`","webhook_secret":"whsec_suite"}`)
	rupiah := connect(c, "midtrans", `{"server_key":"SB-Mid-server-suite"}`)
	foreign := connect(strange, "midtrans", `{"server_key":"SB-Mid-server-other"}`)
	page := c.do(http.MethodGet, "/settings/integrations", nil, nil).Body.String()
	require.Contains(t, page, fmt.Sprintf("https://erp.example.test/webhooks/connectors/%d/%d", company, cards))

	invoice := func(currency, total string) int64 {
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at) VALUES('WEB-'||nextval('ar_invoices_id_seq')||$1,$2,$3,$4::numeric,$4::numeric,'DRAFT',NOW()) RETURNING id`, f.suffix, customer, currency, total)
		c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil, nil)
		require.Equal(t, "POSTED", f.text(`SELECT status::text FROM ar_invoices WHERE id=$1`, id))
		c.do(http.MethodGet, fmt.Sprintf("/finance/ar/invoices/%d", id), nil, nil)
		return id
	}
	start := func(invoice, connection int64) (page, order string) {
		path := fmt.Sprintf("/finance/ar/invoices/%d", invoice)
		_, page = c.tell(path+"/pay-online", url.Values{"connection_id": {fmt.Sprint(connection)}})
		return page, f.text(`SELECT COALESCE(MAX(provider_reference),'') FROM payment_intents WHERE id=(SELECT MAX(id) FROM payment_intents WHERE source_id=$1)`, invoice)
	}
	state := func(invoice int64) string {
		return f.text(`SELECT i.status||' '||COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id=i.id),0)::numeric(18,2) FROM ar_invoices i WHERE i.id=$1`, invoice)
	}
	intent := func(order string) string {
		return f.text(`SELECT status FROM payment_intents WHERE provider_reference=$1`, order)
	}
	send := func(connection int64, header http.Header, body []byte) int {
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", company, connection), bytes.NewReader(body))
		require.NoError(t, err)
		req.RemoteAddr = "192.0.2.7:1"
		req.Header = header
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		return w.Code
	}
	notices := 0
	made := time.Now // when the next card notice was made
	card := func(kind string, object map[string]any) int {
		notices++
		body, err := json.Marshal(map[string]any{"id": fmt.Sprintf("evt_%d_%s", notices, f.suffix), "object": "event", "api_version": "2020-08-27", "created": made().Unix(), "type": kind, "data": map[string]any{"object": object}})
		require.NoError(t, err)
		now := time.Now()
		header := http.Header{"Stripe-Signature": {fmt.Sprintf("t=%d,v1=%s", now.Unix(), hex.EncodeToString(webhook.ComputeSignature(now, body, "whsec_suite")))}}
		code := send(cards, header, body)
		require.Equal(t, code, send(cards, header, body), "sent twice")
		return code
	}
	transfer := func(order, amount string, fields map[string]any) int {
		notice := map[string]any{"order_id": order, "transaction_id": "tx-" + order, "status_code": "200", "gross_amount": amount, "currency": "IDR", "transaction_time": time.Now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02 15:04:05")}
		for k, v := range fields {
			notice[k] = v
		}
		sum := sha512.Sum512([]byte(order + "200" + amount + "SB-Mid-server-suite"))
		notice["signature_key"] = hex.EncodeToString(sum[:])
		body, err := json.Marshal(notice)
		require.NoError(t, err)
		gate.orders[order] = notice // it is asked what the notice means
		return send(rupiah, http.Header{}, body)
	}

	t.Run("by card, in dollars", func(t *testing.T) {
		bill := invoice("USD", "12.50")
		require.EqualValues(t, 125000, f.balance(ledger["AR"]))
		page, order := start(bill, cards)
		require.Contains(t, page, "The payment link is ready")
		require.Contains(t, page, "https://checkout.stripe.test/cs_test_1")
		_, again := start(bill, cards)
		require.Equal(t, order, again, "a second click gives the same page")
		require.Equal(t, "1250", fmt.Sprint(gate.sessions["cs_test_1"]["amount_total"]), "in cents")

		// The customer is on the way: nothing is booked for a page that is only filled in.
		paid := map[string]any{"id": "cs_test_1", "object": "checkout.session", "status": "complete", "payment_status": "unpaid", "payment_intent": "pi_1", "currency": "usd", "amount_total": 1250, "metadata": map[string]any{"odyssey_order_id": order}}
		require.Equal(t, http.StatusAccepted, card("checkout.session.completed", paid))
		work()
		require.Equal(t, "POSTED 0.00", state(bill))
		paid["payment_status"] = "paid"
		require.Equal(t, http.StatusAccepted, card("checkout.session.async_payment_succeeded", paid))
		require.Equal(t, http.StatusAccepted, card("charge.succeeded", map[string]any{"id": "ch_1", "object": "charge", "captured": true, "amount_captured": 1250, "currency": "usd", "payment_intent": "pi_1", "metadata": map[string]any{"odyssey_order_id": order}}))
		work()
		require.Equal(t, "PAID 12.50", state(bill))
		require.EqualValues(t, 0, f.balance(ledger["AR"]))
		require.EqualValues(t, 125000, f.balance(ledger["CASH"]))
		require.Equal(t, "CAPTURED pi_1", f.text(`SELECT status||' '||provider_object_id FROM payment_intents WHERE provider_reference=$1`, order))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ar_payments WHERE number=$1 AND created_by=$2 AND base_amount=125000`, "PAY-ONL-"+order, system))

		// The provider has the money, so it goes back through the provider.
		booked := f.id(`SELECT id FROM ar_payments WHERE number=$1`, "PAY-ONL-"+order)
		require.Contains(t, c.do(http.MethodPost, fmt.Sprintf("/finance/ar/payment-reversals/%d", booked), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}, nil).Body.String(), "come back through it")

		// Another account, a forged notice, and a sale of another shop with the same account.
		require.Equal(t, http.StatusUnauthorized, send(cards, http.Header{"Stripe-Signature": {"t=1,v1=00"}}, []byte(`{}`)))
		before := f.id(`SELECT COUNT(*) FROM outbox_events`)
		require.Equal(t, http.StatusAccepted, card("charge.succeeded", map[string]any{"id": "ch_9", "object": "charge", "captured": true, "amount_captured": 1, "currency": "usd"}))
		paid["metadata"] = map[string]any{"odyssey_order_id": fmt.Sprintf("inv-%d-guess", bill)}
		require.Equal(t, http.StatusAccepted, card("checkout.session.completed", paid))
		require.Equal(t, before, f.id(`SELECT COUNT(*) FROM outbox_events`), "nothing is booked for a payment that was not started here")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM payment_reconciliation_issues WHERE connection_id=$1 AND issue_type='MISSING_LOCAL_INTENT' AND status='OPEN'`, cards))

		// Part of the money goes back, and that part is owed again.
		payment := f.id(`SELECT id FROM payment_intents WHERE provider_reference=$1`, order)
		refund := func(client *sweepClient, form url.Values) (int, string) {
			return client.tell(fmt.Sprintf("/finance/ar/invoices/%d/online-payments/%d/refund", bill, payment), form)
		}
		code, _ := refund(strange, url.Values{"reason": {"x"}})
		require.Equal(t, http.StatusNotFound, code)
		for text, form := range map[string]url.Values{"Give a reason": {}, "more than zero": {"reason": {"x"}, "amount": {"-1"}}, "more than what is left": {"reason": {"x"}, "amount": {"12.51"}}} {
			_, page := refund(c, form)
			require.Contains(t, page, text)
		}
		_, page = refund(c, url.Values{"reason": {"broken"}, "amount": {"2.50"}})
		require.Contains(t, page, "Refund requested")
		work()
		require.Len(t, gate.refunds, 1)
		require.Equal(t, "250 pi_1", gate.refunds[0].Get("amount")+" "+gate.refunds[0].Get("payment_intent"))
		require.Equal(t, "PAID 12.50", state(bill), "asked for, not done")
		money := func(id, amount string, key any) map[string]any {
			return map[string]any{"id": id, "object": "refund", "status": "succeeded", "amount": json.Number(amount), "currency": "usd", "payment_intent": "pi_1", "metadata": key}
		}
		require.Equal(t, http.StatusAccepted, card("refund.updated", money("re_1", "250", map[string]any{"odyssey_order_id": order, "odyssey_refund_key": gate.refunds[0].Get("metadata[odyssey_refund_key]")})))
		work()
		require.Equal(t, "PARTIALLY_REFUNDED", intent(order))
		require.Equal(t, "POSTED 10.00", state(bill))
		require.EqualValues(t, 25000, f.balance(ledger["AR"]))
		require.EqualValues(t, 100000, f.balance(ledger["CASH"]))
		_, page = refund(c, url.Values{"reason": {"x"}, "amount": {"10.01"}})
		require.Contains(t, page, "more than what is left")

		// The rest is given back on the pages of Stripe, which know nothing of our names.
		require.Equal(t, http.StatusAccepted, card("refund.created", money("re_2", "1000", nil)))
		work()
		require.Equal(t, "REFUNDED", intent(order))
		require.Equal(t, "POSTED 0.00", state(bill), "it is owed again")
		require.EqualValues(t, 125000, f.balance(ledger["AR"]))
		require.EqualValues(t, 0, f.balance(ledger["CASH"]))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='payment_intent' AND action='refund' AND entity_id=$1 AND company_id=$2`, fmt.Sprint(payment), company))
	})

	t.Run("in rupiah, with notices in any order", func(t *testing.T) {
		bill := invoice("IDR", "50000")
		page, order := start(bill, rupiah)
		require.Contains(t, page, "https://app.sandbox.midtrans.com/snap/v3/redirection/"+order)
		require.Equal(t, http.StatusAccepted, transfer(order, "50000.00", map[string]any{"transaction_status": "capture", "fraud_status": "challenge"}))
		work()
		require.Equal(t, "POSTED 0.00", state(bill), "the fraud check has not accepted it")
		require.Equal(t, http.StatusAccepted, transfer(order, "50000.00", map[string]any{"transaction_status": "expire"}))
		require.Equal(t, http.StatusAccepted, transfer(order, "50000.00", map[string]any{"transaction_status": "settlement", "fraud_status": "accept"}))
		require.Equal(t, http.StatusAccepted, transfer(order, "50000.00", map[string]any{"transaction_status": "pending"}))
		work()
		require.Equal(t, "SETTLED", intent(order))
		require.Equal(t, "PAID 50000.00", state(bill))

		// Here the news of the payment never came, only that of its refund.
		bill = invoice("IDR", "70000")
		_, order = start(bill, rupiah)
		require.Equal(t, http.StatusAccepted, transfer(order, "70000.00", map[string]any{"transaction_status": "refund", "refund_amount": "70000.00", "refunds": []map[string]any{{"refund_key": "r1", "refund_amount": "30000.00", "reason": "a"}, {"refund_key": "r2", "refund_amount": "40000.00", "reason": "b"}}}))
		work()
		require.Equal(t, "REFUNDED", intent(order))
		require.Equal(t, "POSTED 0.00", state(bill))
		require.Equal(t, "70000.00 -30000.00 -40000.00", f.text(`SELECT STRING_AGG(amount::text,' ' ORDER BY id) FROM ar_payments WHERE ar_invoice_id=$1`, bill), "the payment and both refunds")
	})

	t.Run("when something fails", func(t *testing.T) {
		bill := invoice("IDR", "9000")
		gate.down = true
		page, order := start(bill, rupiah)
		require.Contains(t, page, "refused or did not answer")
		require.Equal(t, "FAILED", intent(order))
		gate.down = false
		_, order = start(bill, rupiah)

		// The database refuses one of the rows: none of the others may stay, or the notice
		// would count as known when it comes again.
		f.exec(`ALTER TABLE outbox_events ADD CONSTRAINT suite_fails CHECK (event_type<>'payment.settled') NOT VALID`)
		settled := map[string]any{"transaction_status": "settlement"}
		require.Equal(t, http.StatusInternalServerError, transfer(order, "9000.00", settled))
		require.Equal(t, "PENDING", intent(order))
		f.exec(`ALTER TABLE outbox_events DROP CONSTRAINT suite_fails`)
		require.Equal(t, http.StatusAccepted, transfer(order, "9000.00", settled))
		work()
		require.Equal(t, "PAID 9000.00", state(bill))

		// A notice that never comes is found by asking.
		bill = invoice("USD", "3.00")
		_, order = start(bill, cards)
		id := f.text(`SELECT provider_object_id FROM payment_intents WHERE provider_reference=$1`, order)
		gate.sessions[id]["payment_status"], gate.sessions[id]["status"], gate.sessions[id]["payment_intent"] = "paid", "complete", "pi_3"
		lookUp()
		require.Equal(t, "PAID 3.00", state(bill))

		// A disabled connection neither takes notices nor sends anything, until it is enabled.
		bill = invoice("IDR", "4000")
		_, order = start(bill, rupiah)
		c.tell(fmt.Sprintf("/settings/integrations/%d/status", rupiah), url.Values{"status": {"disabled"}})
		require.Equal(t, http.StatusServiceUnavailable, transfer(order, "4000.00", settled))
		require.NotContains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/ar/invoices/%d", bill), nil, nil).Body.String(), fmt.Sprintf(`<option value="%d">midtrans`, rupiah))
		page, _ = start(bill, rupiah)
		require.Contains(t, page, "This connection is disabled")
		c.tell(fmt.Sprintf("/settings/integrations/%d/status", rupiah), url.Values{"status": {"healthy"}})
		require.Equal(t, http.StatusAccepted, transfer(order, "4000.00", settled))
		work()
		require.Equal(t, "PAID 4000.00", state(bill))

		// The connection of another company is not there.
		bill = invoice("IDR", "1000")
		page, _ = start(bill, foreign)
		require.Contains(t, page, "the current company does not have")
		require.Equal(t, http.StatusNotFound, strange.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/pay-online", bill), url.Values{"connection_id": {fmt.Sprint(foreign)}}, nil).Code)
	})

	t.Run("whenever the news of money arrives", func(t *testing.T) {
		ago := func(d time.Duration) func() time.Time {
			return func() time.Time { return time.Now().Add(-d) }
		}
		defer func() { made = time.Now }()
		buy := func(payment string) (bill int64, order string) {
			bill = invoice("USD", "10.00")
			_, order = start(bill, cards)
			made = ago(3 * time.Hour)
			require.Equal(t, http.StatusAccepted, card("charge.succeeded", map[string]any{"id": "ch_" + payment, "object": "charge", "captured": true, "amount_captured": 1000, "currency": "usd", "payment_intent": payment, "metadata": map[string]any{"odyssey_order_id": order}}))
			work()
			require.Equal(t, "PAID 10.00", state(bill))
			return bill, order
		}
		back := func(payment, id string, cents int) map[string]any {
			return map[string]any{"id": id, "object": "refund", "status": "succeeded", "amount": cents, "currency": "usd", "payment_intent": payment, "created": made().Unix()}
		}
		dispute := func(payment string) int {
			return card("charge.dispute.created", map[string]any{"id": "dp_" + payment, "object": "dispute", "amount": 1000, "currency": "usd", "payment_intent": payment})
		}
		issues := func(order string) int64 {
			return f.id(`SELECT COUNT(*) FROM payment_reconciliation_issues i JOIN payment_intents p ON p.id=i.payment_intent_id WHERE p.provider_reference=$1 AND i.status='OPEN'`, order)
		}

		// The second of two refunds first.
		bill, order := buy("pi_a")
		made = ago(time.Hour)
		card("refund.created", back("pi_a", "re_a2", 400))
		made = ago(2 * time.Hour)
		card("refund.created", back("pi_a", "re_a1", 600))
		work()
		require.Equal(t, "REFUNDED", intent(order))
		require.Equal(t, "POSTED 0.00", state(bill))
		require.Zero(t, issues(order))
		card("refund.created", back("pi_a", "re_a3", 100)) // more than was paid
		require.EqualValues(t, 1, issues(order))

		// A dispute, and then all of the money. A dispute about what is back already is shown.
		bill, order = buy("pi_b")
		made = ago(2 * time.Hour)
		dispute("pi_b")
		require.Equal(t, "DISPUTED", intent(order))
		made = ago(4 * time.Hour) // whatever the clocks say
		card("refund.created", back("pi_b", "re_b", 1000))
		work()
		require.Equal(t, "REFUNDED", intent(order))
		require.Equal(t, "POSTED 0.00", state(bill))
		dispute("pi_b")
		require.EqualValues(t, 1, issues(order))

		// A card is refused and another accepted, but only the first notice arrives. The page
		// stays on offer, and asking finds the payment of the day before, and its refund.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		made = time.Now
		card("charge.failed", map[string]any{"id": "ch_c1", "object": "charge", "captured": false, "currency": "usd", "payment_intent": "pi_c", "metadata": map[string]any{"odyssey_order_id": order}})
		_, again := start(bill, cards)
		require.Equal(t, order, again)
		page := f.text(`SELECT provider_object_id FROM payment_intents WHERE provider_reference=$1`, order)
		charge := map[string]any{"id": "ch_c2", "object": "charge", "created": time.Now().Add(-26 * time.Hour).Unix()}
		gate.sessions[page]["payment_status"], gate.sessions[page]["status"] = "paid", "complete"
		gate.sessions[page]["payment_intent"] = map[string]any{"id": "pi_c", "object": "payment_intent", "latest_charge": charge}
		f.exec(`UPDATE ar_invoices SET posted_at=posted_at-INTERVAL '3 days' WHERE id=$1`, bill)
		lookUp()
		require.Equal(t, "PAID 10.00", state(bill))
		yesterday := time.Now().Add(-26 * time.Hour).Format(time.DateOnly)
		require.Equal(t, yesterday, f.text(`SELECT paid_at::date::text FROM ar_payments WHERE number=$1`, "PAY-ONL-"+order))
		gate.intents["pi_c"] = map[string]any{"id": "pi_c", "object": "payment_intent", "status": "succeeded", "amount_received": 1000, "currency": "usd", "latest_charge": charge}
		made = ago(25 * time.Hour)
		gate.made = []map[string]any{back("pi_c", "re_c", 1000)}
		lookUp()
		require.Equal(t, "REFUNDED", intent(order))
		require.Equal(t, "POSTED 0.00", state(bill))
		require.Zero(t, issues(order))

		// Midtrans: paid three days after the customer chose a bank, which is not when the
		// money came.
		wib := func(t time.Time) string {
			return t.In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02 15:04:05")
		}
		pay := func(status string) (int64, string) {
			bill := invoice("IDR", "5000")
			f.exec(`UPDATE ar_invoices SET posted_at=posted_at-INTERVAL '9 days' WHERE id=$1`, bill)
			_, order := start(bill, rupiah)
			require.Equal(t, http.StatusAccepted, transfer(order, "5000.00", map[string]any{"transaction_status": status, "fraud_status": "accept", "transaction_time": wib(time.Now().AddDate(0, 0, -4)), "settlement_time": wib(time.Now().Add(-26 * time.Hour))}))
			work()
			require.Equal(t, "PAID 5000.00", state(bill))
			require.Equal(t, yesterday, f.text(`SELECT paid_at::date::text FROM ar_payments WHERE number=$1`, "PAY-ONL-"+order))
			return bill, order
		}
		reversed := func(order string) string {
			return f.text(`SELECT COALESCE(MAX(r.paid_at)::date::text,'-') FROM ar_payments r JOIN ar_payments p ON p.id=COALESCE(r.reverses_id,r.refunds_id) WHERE p.number=$1`, "PAY-ONL-"+order)
		}
		today := time.Now().Format(time.DateOnly)
		for _, end := range []struct{ paid, status string }{{"capture", "cancel"}, {"settlement", "deny"}} {
			bill, order = pay(end.paid)
			transfer(order, "5000.00", map[string]any{"transaction_status": "deny", "transaction_id": "another-card"})
			work()
			require.Equal(t, "PAID 5000.00", state(bill), "another attempt was refused")
			transfer(order, "5000.00", map[string]any{"transaction_status": end.status, "transaction_time": wib(time.Now().AddDate(0, 0, -4))})
			work()
			require.Equal(t, "CANCELLED", intent(order), end.status)
			require.Equal(t, "POSTED 0.00", state(bill), end.status)
			require.Equal(t, today, reversed(order))
			require.Zero(t, issues(order))
		}
		// Another attempt on the same page: the first is cancelled before any money came, or
		// after. The second one counts.
		bill = invoice("IDR", "7000")
		_, order = start(bill, rupiah)
		attempt := func(status, name string) {
			require.Equal(t, http.StatusAccepted, transfer(order, "7000.00", map[string]any{"transaction_status": status, "transaction_id": name, "transaction_time": wib(time.Now())}))
			work()
		}
		attempt("pending", "first")
		attempt("cancel", "first")
		attempt("settlement", "second")
		require.Equal(t, "SETTLED", intent(order))
		require.Equal(t, "PAID 7000.00", state(bill))
		attempt("deny", "second")
		require.Equal(t, "POSTED 0.00", state(bill))
		attempt("capture", "second") // the same one again is no new money
		require.Equal(t, "POSTED 0.00", state(bill))
		require.EqualValues(t, 1, issues(order))
		attempt("capture", "third")
		attempt("settlement", "third")
		require.Equal(t, "PAID 7000.00", state(bill))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ar_payments WHERE number=$1`, "PAY-ONL-"+order+"-2"))
		attempt("cancel", "third")
		require.Equal(t, "POSTED 0.00", state(bill))
		require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM ar_payments WHERE ar_invoice_id=$1`, bill))

		// A refusal and, much later, a payment whose notices were both lost: asked once more.
		bill = invoice("IDR", "7000")
		_, order = start(bill, rupiah)
		attempt("deny", "first")
		f.exec(`UPDATE payment_intents SET created_at=NOW()-INTERVAL '3 days',updated_at=NOW()-INTERVAL '3 days' WHERE provider_reference=$1`, order)
		f.exec(`UPDATE ar_invoices SET posted_at=posted_at-INTERVAL '3 days' WHERE id=$1`, bill)
		gate.orders[order]["transaction_status"], gate.orders[order]["transaction_id"] = "deny", "first"
		ask := func() {
			_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, nil).Reconcile(t.Context())
			work()
		}
		gate.orders[order]["transaction_status"], gate.orders[order]["transaction_id"] = "settlement", "second"
		ask()
		require.Equal(t, "PAID 7000.00", state(bill))
		// The bank takes it back, and only a lookup says so.
		gate.orders[order]["transaction_status"] = "deny"
		lookUp()
		require.Equal(t, "POSTED 0.00", state(bill))

		// The page of a bank transfer that failed is used up; the next click makes another.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		card("checkout.session.async_payment_failed", map[string]any{"id": "cs_x", "object": "checkout.session", "status": "complete", "payment_status": "unpaid", "currency": "usd", "amount_total": 1000, "metadata": map[string]any{"odyssey_order_id": order}})
		require.Equal(t, "FAILED", intent(order))
		_, again = start(bill, cards)
		require.NotEqual(t, order, again)

		_, order = pay("settlement")
		transfer(order, "5000.00", map[string]any{"transaction_status": "refund", "transaction_time": wib(time.Now().AddDate(0, 0, -4)), "settlement_time": wib(time.Now().Add(-26 * time.Hour)), "refunds": []map[string]any{{"refund_key": "k" + order, "refund_amount": "5000.00", "created_at": wib(time.Now())}}})
		work()
		require.Equal(t, today, reversed(order))
	})

	t.Run("more, less or later than it should be", func(t *testing.T) {
		made = time.Now
		issues := func() string {
			return f.text(`SELECT COALESCE(STRING_AGG(issue_type||' '||COALESCE(details,''),' | ' ORDER BY id),'') FROM payment_reconciliation_issues WHERE company_id=$1 AND status='OPEN' AND issue_type NOT IN ('MISSING_LOCAL_INTENT','LOOKUP_FAILED')`, company)
		}
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		f.exec(`UPDATE outbox_events SET published_at=NOW() WHERE published_at IS NULL`)
		pays := func(order, payment string, cents int) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, card("charge.succeeded", map[string]any{"id": "ch_" + payment, "object": "charge", "captured": true, "amount_captured": cents, "currency": "usd", "payment_intent": payment, "metadata": map[string]any{"odyssey_order_id": order}}))
			work()
		}
		refund := func(payment, id, status string, cents int) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, card("refund.updated", map[string]any{"id": id, "object": "refund", "status": status, "failure_reason": map[string]any{"failed": "lost_or_stolen_card"}[status], "amount": cents, "currency": "usd", "payment_intent": payment, "created": made().Unix()}))
			work()
		}
		books := func() string {
			return fmt.Sprintf("%d %d %d", f.balance(ledger["AR"]), f.balance(ledger["CASH"]), f.balance(difference))
		}
		unused := func(order string) string {
			return f.text(`SELECT COALESCE((SELECT open::numeric(18,2)::text FROM payment_credits WHERE number=$1),'none')`, "PAY-ONL-"+order)
		}
		const page = "/finance/ar/online-payments"
		see := func(client *sweepClient) string { return client.do(http.MethodGet, page, nil, nil).Body.String() }
		first := func() int64 {
			return f.id(`SELECT MIN(id) FROM payment_reconciliation_issues WHERE company_id=$1 AND status='OPEN' AND issue_type NOT IN ('MISSING_LOCAL_INTENT','LOOKUP_FAILED')`, company)
		}
		require.Contains(t, see(c), "Online payments that need attention")

		// Two pages are open, and the customer pays both. The dollar has risen meanwhile.
		before := books()
		bill := invoice("USD", "10.00")
		_, one := start(bill, cards)
		f.exec(`UPDATE payment_intents SET amount=9.99 WHERE provider_reference=$1`, one) // so that it is not offered again
		_, two := start(bill, cards)
		require.NotEqual(t, one, two)
		f.exec(`UPDATE payment_intents SET amount=10 WHERE provider_reference=$1`, one)
		f.exec(`UPDATE fx_daily_rates SET rate=11000 WHERE quote_currency='USD'`)
		pays(one, "pi_d1", 1000)
		pays(two, "pi_d2", 1000)
		require.Equal(t, "PAID 10.00", state(bill))
		require.Equal(t, "0.00 10.00", unused(one)+" "+unused(two))
		require.Contains(t, issues(), "NOTHING_OWED 10.00 USD, invoice ")
		require.Contains(t, see(c), "or refund it on the page of its invoice")
		require.NotContains(t, see(strange), "NOTHING")
		require.NotContains(t, see(strange), two)
		require.Equal(t, http.StatusNotFound, strange.do(http.MethodPost, fmt.Sprintf("%s/%d/settle", page, first()), url.Values{"note": {"x"}}, nil).Code)
		f.user("looks", company, "finance.ar.view")
		reader := f.signIn("looks")
		require.NotContains(t, see(reader), "Dealt with")
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, fmt.Sprintf("%s/%d/settle", page, first()), url.Values{"note": {"x"}}, nil).Code)
		seen := func() string { return f.text(`SELECT details FROM payment_reconciliation_issues WHERE id=$1`, first()) }
		settle := func(seen, note, want string) {
			t.Helper()
			_, said := c.tell(fmt.Sprintf("%s/%d/settle", page, first()), url.Values{"note": {note}, "seen": {seen}})
			require.Contains(t, said, want)
		}
		settle(seen(), " ", "Say what has been done")
		settle("something else", "refunded", "There is more news about this payment")
		require.Contains(t, see(c), `name="seen" value="`+seen()+`"`)
		settle(strings.ReplaceAll(seen(), "\n", "\r\n"), "refunded", "Noted as dealt with")
		require.Empty(t, issues())

		// The second one goes back in two parts, and the invoice does not notice.
		refund("pi_d2", "re_d1", "succeeded", 250)
		require.Equal(t, "7.50", unused(two))
		refund("pi_d2", "re_d1", "succeeded", 250)
		refund("pi_d2", "re_d2", "succeeded", 750)
		require.Equal(t, "PAID 10.00 REFUNDED", state(bill)+" "+intent(two))
		require.Equal(t, "0.00", unused(two))

		// A part of the first goes back; the exchange gain of that part goes with it. Then it turns out that the
		// refund did not arrive.
		refund("pi_d1", "re_d3", "succeeded", 333)
		require.Equal(t, "POSTED 6.67 PARTIALLY_REFUNDED", state(bill)+" "+intent(one))
		require.EqualValues(t, -6670, f.balance(difference), "a gain of a thousand for each dollar that stayed")
		refund("pi_d1", "re_d3", "failed", 333)
		require.Equal(t, "CAPTURED", intent(one))
		require.Equal(t, "POSTED 6.67 3.33", state(bill)+" "+unused(one))
		require.Contains(t, issues(), "REFUND_FAILED 3.33 USD re_d3: lost_or_stolen_card")
		refund("pi_d1", "re_d3", "failed", 333)
		require.Equal(t, "3.33", unused(one), "once")
		refund("pi_d1", "re_d4", "succeeded", 1000)
		require.Equal(t, "POSTED 0.00 REFUNDED", state(bill)+" "+intent(one))
		require.Equal(t, "0.00", unused(one))
		f.exec(`UPDATE fx_daily_rates SET rate=10000 WHERE quote_currency='USD'`)
		c.tell(fmt.Sprintf("/finance/ar/invoices/%d/void", bill), url.Values{"void_reason": {"over"}, "reason": {"over"}})
		require.Equal(t, before, books(), "nothing is left of it")

		// A customer pays an invoice that was voided while they looked for their card.
		bill = invoice("USD", "4.00")
		_, order := start(bill, cards)
		c.tell(fmt.Sprintf("/finance/ar/invoices/%d/void", bill), url.Values{"void_reason": {"wrong"}, "reason": {"wrong"}})
		require.Equal(t, "VOID 0.00", state(bill))
		pays(order, "pi_v", 400)
		require.Equal(t, "VOID 0.00 4.00", state(bill)+" "+unused(order))
		require.Contains(t, issues(), "is VOID")
		credits := c.do(http.MethodGet, "/finance/ar/credits", nil, nil).Body.String()
		require.Contains(t, credits, "PAY-ONL-"+order)
		require.Contains(t, c.do(http.MethodGet, "/finance/ar/payments", nil, nil).Body.String(), "PAY-ONL-"+order)
		require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/ar/customer-statement?customer=%d", customer), nil, nil).Body.String(), "PAY-ONL-"+order)

		// Disputes: the bank decides for the shop, and then for the customer.
		dispute := func(kind, payment, status string) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, card("charge.dispute."+kind, map[string]any{"id": "dp_" + payment + kind[:1], "object": "dispute", "amount": 1000, "currency": "usd", "payment_intent": payment, "status": status, "reason": "fraudulent"}))
			work()
		}
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_w", 1000)
		dispute("created", "pi_w", "needs_response")
		require.Equal(t, "DISPUTED DISPUTED 10.00 USD: fraudulent", intent(order)+" "+issues())
		require.Contains(t, see(c), "Answer on the pages of the provider")
		dispute("closed", "pi_w", "won")
		require.Equal(t, "CAPTURED PAID 10.00", intent(order)+" "+state(bill))
		require.Empty(t, issues())
		dispute("created", "pi_w", "needs_response")
		dispute("closed", "pi_w", "lost")
		require.Equal(t, "REFUNDED POSTED 0.00", intent(order)+" "+state(bill))
		require.Empty(t, issues())

		// The refund form, sent twice, asks once.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_t", 1000)
		body := c.do(http.MethodGet, fmt.Sprintf("/finance/ar/invoices/%d", bill), nil, nil).Body.String()
		require.Contains(t, body, `data-confirm="Kembalikan USD {amount} ke pelanggan? / Give USD {amount} back to the customer?"`)
		require.Contains(t, body, `name="amount" inputmode="decimal" required value="10.00"`)
		_, rest, _ := strings.Cut(body, `name="refund_key" value="`)
		form := url.Values{"refund_key": {rest[:36]}, "amount": {"3.00"}, "reason": {"broken"}}
		asked, started := len(gate.refunds), f.id(`SELECT id FROM payment_intents WHERE provider_reference=$1`, order)
		for range 2 {
			c.tell(fmt.Sprintf("/finance/ar/invoices/%d/online-payments/%d/refund", bill, started), form)
		}
		work()
		require.Len(t, gate.refunds, asked+1)

		// The provider does not take the request, five times.
		gate.down = true
		form.Set("refund_key", "")
		c.tell(fmt.Sprintf("/finance/ar/invoices/%d/online-payments/%d/refund", bill, started), form)
		for range 5 {
			f.exec(`UPDATE connector_outbox_commands SET next_attempt=NOW() WHERE state='pending'`)
			work()
		}
		gate.down = false
		require.Regexp(t, `REFUND_FAILED 3\.00 USD refund-\d+-[0-9a-f-]+: `, issues())
		require.Equal(t, "PAID 10.00", state(bill))

		// The answer of the provider is lost, five times. Nobody knows whether it made the refund, so the amount stays
		// reserved, and the same refund is asked for again.
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		doubtful := invoice("USD", "10.00")
		_, order = start(doubtful, cards)
		pays(order, "pi_u", 1000)
		uncertain := f.id(`SELECT id FROM payment_intents WHERE provider_reference=$1`, order)
		asks := func(key, amount string) string {
			c.quiet()
			_, said := c.tell(fmt.Sprintf("/finance/ar/invoices/%d/online-payments/%d/refund", doubtful, uncertain), url.Values{"refund_key": {key}, "amount": {amount}, "reason": {"broken"}})
			return said
		}
		tries := func(times int) {
			for range times {
				f.exec(`UPDATE connector_outbox_commands SET next_attempt=NOW() WHERE state IN ('pending','processing')`)
				work()
			}
		}
		of := func(key string) string {
			return f.text(`SELECT COALESCE((SELECT r.status||' '||o.state||' '||o.attempts||' '||CASE WHEN d.replayed_at IS NULL THEN CASE WHEN d.alerted_at IS NULL THEN 'untold' ELSE 'told' END ELSE 'closed' END
				FROM payment_refunds r JOIN connector_outbox_commands o ON o.payload->>'refund_key'=r.provider_reference LEFT JOIN connector_dead_letter_events d ON d.command_id=o.id WHERE r.provider_reference LIKE '%'||LEFT($1,13) AND r.payment_intent_id=$2),'')`, key, uncertain)
		}
		at := func(key, do string) string {
			c.quiet()
			_, said := c.tell(fmt.Sprintf("/settings/integrations/%d/commands/%d/%s", cards, f.id(`SELECT id FROM connector_outbox_commands WHERE payload->>'refund_key' LIKE '%'||LEFT($1,13)`, key), do), nil)
			return said
		}
		k1, k2 := uuid.NewString(), uuid.NewString()
		gate.silent, gate.keys = true, nil
		asks(k1, "10.00")
		tries(5)
		require.Equal(t, "PENDING dead_letter 5 untold", of(k1))
		require.Contains(t, issues(), "REFUND_UNKNOWN 10.00 USD ")
		require.Contains(t, see(c), "Nobody knows whether the provider has made this refund")
		sent := len(gate.refunds)
		require.Contains(t, asks(k2, "10.00"), "more than what is left")
		tries(1)
		require.Len(t, gate.refunds, sent, "it would be paid twice")
		gate.silent = false
		require.Contains(t, at(k1, "repeat"), "It is sent again within a minute")
		tries(1)
		require.Equal(t, "PROCESSING completed 1 closed", of(k1))
		require.Len(t, slices.Compact(slices.Clone(gate.keys)), 1, "always the same refund")
		require.NotEmpty(t, gate.keys[0])

		// The provider had taken it, and the worker stopped before it wrote that down. A refusal later says nothing.
		f.exec(`UPDATE connector_outbox_commands SET state='processing',attempts=5 WHERE payload->>'refund_key' LIKE '%'||LEFT($1,13)`, k1)
		tries(1)
		require.Equal(t, "PROCESSING dead_letter 5 untold", of(k1))
		gate.down = true
		at(k1, "repeat")
		tries(5)
		gate.down = false
		require.Equal(t, "PROCESSING dead_letter 5 untold", of(k1))
		require.Contains(t, asks(k2, "10.00"), "more than what is left")

		// Somebody has looked: it was not made. The amount is free, for this refund or for another one.
		require.Contains(t, at(k1, "close"), "Closed")
		require.Equal(t, "FAILED failed 5 closed", of(k1))
		require.NotContains(t, issues(), "REFUND_UNKNOWN")
		require.Contains(t, at(k1, "repeat"), "nothing was done")
		asks(k1, "4.00")
		asks(k1, "10.00")
		require.Equal(t, "PENDING pending 0 closed", of(k1), "the same form again")

		// Five refusals, once more with the same key, and then the worker stops: people are told again.
		gate.down = true
		tries(5)
		require.Equal(t, "FAILED dead_letter 5 untold", of(k1))
		require.Contains(t, at(k1, "repeat"), "nothing was done", "its amount may be with another refund")
		f.exec(`UPDATE connector_dead_letter_events SET alerted_at=NOW()`)
		asks(k1, "10.00")
		f.exec(`UPDATE connector_outbox_commands SET state='processing',attempts=5 WHERE payload->>'refund_key' LIKE '%'||LEFT($1,13)`, k1)
		tries(1)
		gate.down = false
		require.Equal(t, "PENDING dead_letter 5 untold", of(k1))

		// One answer is lost, and then the provider refuses: it may have made it all the same.
		require.Contains(t, at(k1, "close"), "Closed")
		asks(k1, "10.00")
		gate.silent = true
		tries(1)
		gate.silent, gate.down = false, true
		tries(4)
		gate.down = false
		require.Equal(t, "PENDING dead_letter 5 untold", of(k1))
		require.Contains(t, issues(), "REFUND_UNKNOWN")
		settle(seen(), "looked", "This amount is still reserved")

		// It is asked what it has made before it is asked again.
		gate.made = []map[string]any{{"id": "re_u", "object": "refund", "status": "pending", "amount": 1000, "currency": "usd", "payment_intent": "pi_u", "metadata": map[string]any{"odyssey_refund_key": f.text(`SELECT provider_reference FROM payment_refunds WHERE provider_reference LIKE '%'||LEFT($1,13)`, k1)}}}
		sent = len(gate.refunds)
		at(k1, "repeat")
		tries(1)
		require.Equal(t, "PROCESSING completed 1 closed", of(k1))
		require.Len(t, gate.refunds, sent)
		gate.made = nil

		// The provider says itself that it made it.
		key := f.text(`SELECT provider_reference FROM payment_refunds WHERE provider_reference LIKE '%'||LEFT($1,13)`, k1)
		require.Equal(t, http.StatusAccepted, card("refund.updated", map[string]any{"id": "re_u", "object": "refund", "status": "succeeded", "amount": 1000, "currency": "usd", "payment_intent": "pi_u", "created": made().Unix(), "metadata": map[string]any{"odyssey_refund_key": key}}))
		work()
		require.Equal(t, "REFUNDED POSTED 0.00", intent(order)+" "+state(doubtful))
		require.NotContains(t, issues(), "REFUND_UNKNOWN")

		// The month is closed, so the news cannot be booked. Whoever opens it again tries again.
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		f.exec(`ALTER TABLE ar_payments ADD CONSTRAINT suite_closed CHECK (refunds_id IS NULL) NOT VALID`)
		refund("pi_t", "re_t", "succeeded", 1000)
		for range 10 {
			f.exec(`UPDATE outbox_events SET next_attempt_at=NOW() WHERE published_at IS NULL`)
			work()
		}
		f.exec(`UPDATE outbox_events SET next_attempt_at=NOW() WHERE published_at IS NULL`)
		alerts := &alertList{}
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, alerts).Reconcile(t.Context())
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, alerts).Reconcile(t.Context())
		require.Contains(t, issues(), "suite_closed")
		require.Equal(t, 1, alerts.of("NOT_BOOKED"), "people are told once")
		require.Contains(t, see(c), "Remove the cause, and try again")
		f.exec(`ALTER TABLE ar_payments DROP CONSTRAINT suite_closed`)
		_, said := c.tell(fmt.Sprintf("%s/%d/again", page, first()), url.Values{"seen": {seen()}})
		require.Contains(t, said, "the result shows within a few minutes")
		work()
		require.Equal(t, "POSTED 0.00", state(bill))
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, nil).Reconcile(t.Context())
		require.Empty(t, issues())

		// News about one payment are booked in their order. What fails holds up what comes after it, and is shown
		// with what it is; closing it goes on with the next.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_o", 1000)
		f.exec(`ALTER TABLE ar_payments ADD CONSTRAINT suite_closed CHECK (refunds_id IS NULL OR amount<>-1) NOT VALID`)
		refund("pi_o", "re_o1", "succeeded", 100)
		refund("pi_o", "re_o2", "succeeded", 700)
		require.Equal(t, "PAID 10.00", state(bill), "the second waits for the first")
		f.exec(`UPDATE outbox_events SET publish_attempts=10,next_attempt_at=NOW() WHERE published_at IS NULL AND payload->'payment'->>'refund_id'='re_o1'`)
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, nil).Reconcile(t.Context())
		require.Contains(t, issues(), "NOT_BOOKED payment.partially_refunded 1.00 USD re_o1: ")
		settle(seen(), "booked by hand", "Noted as dealt with")
		work()
		require.Equal(t, "POSTED 3.00", state(bill))
		f.exec(`ALTER TABLE ar_payments DROP CONSTRAINT suite_closed`)

		// A refund fails after the next one was made. Two workers may not mix them up.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_q", 1000)
		refund("pi_q", "re_q1", "succeeded", 1000)
		tells := func(id, status string) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, card("refund.updated", map[string]any{"id": id, "object": "refund", "status": status, "amount": 1000, "currency": "usd", "payment_intent": "pi_q", "created": made().Unix()}))
		}
		tells("re_q1", "failed")
		tells("re_q2", "succeeded")
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() { _ = dispatcher.ProcessPending(context.WithoutCancel(t.Context()), 100) })
		}
		workers.Wait()
		work()
		require.Equal(t, "REFUNDED POSTED 0.00 0.00", intent(order)+" "+state(bill)+" "+unused(order))
		require.Equal(t, "10.00 -10.00 10.00 -10.00", f.text(`SELECT STRING_AGG(amount::text,' ' ORDER BY id) FROM ar_payments WHERE ar_invoice_id=$1`, bill))

		// The news that it failed comes before the news that it was made.
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_e", 1000)
		refund("pi_e", "re_e0", "failed", 200)
		refund("pi_e", "re_e1", "failed", 100)
		refund("pi_e", "re_e2", "failed", 200)
		refund("pi_e", "re_e1", "succeeded", 100)
		require.Equal(t, "CAPTURED PAID 10.00", intent(order)+" "+state(bill))
		require.Equal(t, "REFUND_FAILED 2.00 USD re_e0: lost_or_stolen_card\n1.00 USD re_e1: lost_or_stolen_card\n2.00 USD re_e2: lost_or_stolen_card", issues(), "each of them")

		// Nobody can take a payment back by hand while its money is contested.
		booked := f.id(`SELECT id FROM ar_payments WHERE number=$1`, "PAY-ONL-"+order)
		byHand := func() string {
			return c.do(http.MethodPost, fmt.Sprintf("/finance/ar/payment-reversals/%d", booked), url.Values{"day": {shared.BusinessToday().Format(time.DateOnly)}, "reason": {"x"}}, nil).Body.String()
		}
		dispute("closed", "pi_e", "won") // the news that it began comes later, and is old then
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		dispute("created", "pi_e", "needs_response")
		require.Equal(t, "CAPTURED", intent(order))
		require.Equal(t, http.StatusAccepted, card("charge.dispute.created", map[string]any{"id": "dp_another", "object": "dispute", "amount": 1000, "currency": "usd", "payment_intent": "pi_e", "status": "needs_response"}))
		require.Equal(t, "DISPUTED", intent(order))
		require.Contains(t, byHand(), "come back through it")
		refund("pi_e", "re_e3", "succeeded", 100)
		require.Equal(t, "PARTIALLY_REFUNDED", intent(order))
		require.Contains(t, byHand(), "come back through it")

		// Refunds in many parts leave no cent, at a rate that makes some.
		f.exec(`UPDATE payment_reconciliation_issues SET status='RESOLVED' WHERE status='OPEN'`)
		f.exec(`UPDATE fx_daily_rates SET rate=10000.0049 WHERE quote_currency='USD'`)
		before = books()
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		f.exec(`UPDATE fx_daily_rates SET rate=11111.3337 WHERE quote_currency='USD'`)
		pays(order, "pi_z", 1000)
		for i, cents := range []int{333, 111, 7, 149, 400} {
			refund("pi_z", fmt.Sprint("re_z", i), "succeeded", cents)
		}
		require.Equal(t, "REFUNDED POSTED 0.00", intent(order)+" "+state(bill))
		receivable := func() string {
			return f.text(`SELECT SUM(l.debit-l.credit)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.company_id=$2`, ledger["AR"], company)
		}
		open := receivable()
		_, order = start(bill, cards)
		pays(order, "pi_z2", 1000)
		require.Equal(t, "PAID 10.00", state(bill), "paid again")
		require.Equal(t, "100000.05", f.text(`SELECT $1::numeric-$2::numeric`, open, receivable()), "to the cent what the invoice was booked at")
		refund("pi_z2", "re_z9", "succeeded", 1000)
		require.Equal(t, open, receivable())
		c.tell(fmt.Sprintf("/finance/ar/invoices/%d/void", bill), url.Values{"void_reason": {"over"}, "reason": {"over"}})
		require.Equal(t, before, books())
		f.exec(`UPDATE fx_daily_rates SET rate=10000 WHERE quote_currency='USD'`)

		// News of the release before, which gave refunds no name: a part, and then the rest. The notice of a provider
		// itself says what was paid, and not what went back.
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_f", 1000)
		former := func(kind, payload string) {
			f.exec(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload) SELECT $1,gen_random_uuid(),$2,'PaymentIntent',id,$4::jsonb FROM payment_intents WHERE provider_reference=$3`, company, kind, order, payload)
			work()
		}
		news := func(amount string) string {
			return fmt.Sprintf(`{"payment":{"source_type":"ar_invoice","source_id":%d,"reference":%q,"amount":%q,"currency":"USD","occurred_at":%q}}`, bill, order, amount, time.Now().Format(time.RFC3339))
		}
		former("payment.partially_refunded", news("2.00"))
		require.Equal(t, "POSTED 8.00", state(bill))
		former("payment.refunded", news("8.00"))
		require.Equal(t, "POSTED 0.00", state(bill))
		former("payment.partially_refunded", fmt.Sprintf(`{"order_id":%q,"gross_amount":"10.00","currency":"USD"}`, order))
		require.Contains(t, f.text(`SELECT last_error FROM outbox_events WHERE id=(SELECT MAX(id) FROM outbox_events)`), "does not say how much was refunded")
		f.exec(`UPDATE outbox_events SET published_at=NOW() WHERE published_at IS NULL`)

		// Sales of another shop with the same account come last, and people hear of them once.
		for i := range 3 {
			f.exec(`INSERT INTO payment_reconciliation_issues(company_id,connection_id,provider,provider_reference,issue_type,first_seen_at) VALUES($1,$2,'stripe',$3,'MISSING_LOCAL_INTENT',NOW()-INTERVAL '1 year')`, company, cards, fmt.Sprint("elsewhere-", i))
		}
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_y", 1000)
		dispute("created", "pi_y", "needs_response")
		shown := see(c)
		require.Less(t, strings.Index(shown, order), strings.Index(shown, "elsewhere-0"))
		alerts = &alertList{}
		_, _ = connectors.NewPaymentReconciliationService(store, registry, quiet, nil, alerts).Reconcile(t.Context())
		require.Equal(t, "1 1", fmt.Sprint(alerts.of("MISSING_LOCAL_INTENT"), alerts.of("DISPUTED")))
		f.exec(`DELETE FROM payment_reconciliation_issues WHERE provider_reference LIKE 'elsewhere-%'`)

		// A form that was used is not used for another amount.
		form = url.Values{"refund_key": {"3f1d8a52-7c1e-4a4e-9b52-0c5a1d2e3f40"}, "amount": {"1.00"}, "reason": {"x"}}
		bill = invoice("USD", "10.00")
		_, order = start(bill, cards)
		pays(order, "pi_k", 1000)
		target := fmt.Sprintf("/finance/ar/invoices/%d/online-payments/%d/refund", bill, f.id(`SELECT id FROM payment_intents WHERE provider_reference=$1`, order))
		_, said = c.tell(target, form)
		require.Contains(t, said, "Refund requested")
		form.Set("amount", "5.00")
		_, said = c.tell(target, form)
		require.Contains(t, said, "This form was used for another amount already")

		// In rupiah: a note after a refund settles what was refunded, and one before it leaves the invoice alone.
		note := func(bill int64, amount string) {
			t.Helper()
			id := f.id(`INSERT INTO ar_credit_notes(number,ar_invoice_id,customer_id,currency,subtotal,tax_amount,total,status,created_by) SELECT 'CNO-'||nextval('ar_invoices_id_seq')||$3,id,customer_id,currency,$2::numeric,0,$2::numeric,'DRAFT',$4 FROM ar_invoices WHERE id=$1 RETURNING id`, bill, amount, f.suffix, system)
			c.do(http.MethodPost, fmt.Sprintf("/finance/ar/credit-notes/%d/post", id), nil, nil)
			require.Equal(t, "POSTED", f.text(`SELECT status FROM ar_credit_notes WHERE id=$1`, id))
		}
		back := func(order, amount, key string) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, transfer(order, "8000.00", map[string]any{"transaction_status": "partial_refund", "refunds": []map[string]any{{"refund_key": key, "refund_amount": amount, "reason": "a"}}}))
			work()
		}
		for _, noteFirst := range []bool{true, false} {
			bill = invoice("IDR", "8000")
			_, order = start(bill, rupiah)
			require.Equal(t, http.StatusAccepted, transfer(order, "8000.00", map[string]any{"transaction_status": "settlement"}))
			work()
			if noteFirst {
				note(bill, "1000")
				require.Equal(t, "PAID 7000.00 1000.00", state(bill)+" "+unused(order))
				back(order, "1000.00", "n1")
			} else {
				back(order, "1000.00", "n2")
				require.Equal(t, "POSTED 7000.00 0.00", state(bill)+" "+unused(order))
				note(bill, "1000")
			}
			require.Equal(t, "PAID 7000.00 0.00", state(bill)+" "+unused(order))
		}

		// Somebody who has seen a notice makes one of a refund. Midtrans is asked, and knows nothing of it.
		forged := map[string]any{"order_id": order, "transaction_id": "tx-" + order, "status_code": "200", "gross_amount": "8000.00", "transaction_status": "refund", "refund_key": "mine", "refund_amount": "8000.00"}
		sum := sha512.Sum512([]byte(order + "200" + "8000.00" + "SB-Mid-server-suite"))
		forged["signature_key"] = hex.EncodeToString(sum[:])
		raw, err := json.Marshal(forged)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, send(rupiah, http.Header{}, raw))
		work()
		require.Equal(t, "PAID 7000.00", state(bill))
	})

	t.Run("behind a hundred links that nobody opened", func(t *testing.T) {
		f.exec(`UPDATE payment_intents SET looked_up_at=NOW()`)
		f.exec(`INSERT INTO payment_intents(company_id,connection_id,source_type,source_id,amount,currency,status,provider_reference,checkout_url,created_at,updated_at)
			SELECT $1,$2,'ar_invoice',0,1,'IDR','PENDING','unopened-'||n,'https://x.test',NOW()-n*INTERVAL '1 hour',NOW()-INTERVAL '1 hour' FROM generate_series(1,100) n`, company, rupiah)
		bill := invoice("IDR", "6000")
		_, order := start(bill, rupiah)
		gate.orders[order]["transaction_status"], gate.orders[order]["transaction_id"] = "settlement", "tx-"+order
		delete(gate.orders, "unopened-1")
		f.exec(`UPDATE payment_intents SET updated_at=NOW()-INTERVAL '1 hour',created_at=NOW()-INTERVAL '1 hour' WHERE provider_reference=$1`, order)
		opened := f.id(`SELECT COUNT(*) FROM payment_reconciliation_issues`)
		for range 2 {
			_, err := connectors.NewPaymentReconciliationService(store, registry, quiet, nil, nil).Reconcile(t.Context())
			require.NoError(t, err)
		}
		work()
		require.Equal(t, "PAID 6000.00", state(bill))
		require.Equal(t, opened, f.id(`SELECT COUNT(*) FROM payment_reconciliation_issues`))
		require.Equal(t, "47 53", f.text(`SELECT COUNT(*) FILTER (WHERE status='PENDING')||' '||COUNT(*) FILTER (WHERE status='EXPIRED') FROM payment_intents WHERE provider_reference LIKE 'unopened-%'`), "those of the last two days can still be opened")
	})

	// Customers have no account here.
	anonymous := httptest.NewRecorder()
	f.router.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, "/pay/done", nil))
	require.Equal(t, http.StatusOK, anonymous.Code)

	t.Run("a customer pays from the portal", func(t *testing.T) {
		bill, done := invoice("IDR", "150000"), invoice("IDR", "10")
		f.exec(`UPDATE ar_invoices SET status='PAID' WHERE id=$1`, done)
		guest := func(name string, of int64) *sweepClient {
			user := f.user(name, company)
			f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1`, user)
			f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, user, of)
			return f.signIn(name)
		}
		buyer := guest("buyer", customer)
		neighbour := guest("neighbour", f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'x',$2,$3) RETURNING id`, "N"+f.suffix, company, system))
		pay := fmt.Sprintf("/portal/customer/invoices/%d/pay", bill)
		list := func(c *sweepClient) string {
			return c.do(http.MethodGet, "/portal/app?view=invoices", nil, nil).Body.String()
		}
		require.Contains(t, list(buyer), `action="`+pay+`"`)
		require.NotContains(t, list(buyer), fmt.Sprintf("/invoices/%d/pay", done))
		require.NotContains(t, list(neighbour), pay)
		way := url.Values{"way": {fmt.Sprint(rupiah)}}
		require.Equal(t, http.StatusNotFound, neighbour.do(http.MethodPost, pay, way, nil).Code)
		require.Equal(t, http.StatusNotFound, buyer.do(http.MethodPost, fmt.Sprintf("/portal/customer/invoices/%d/pay", done), way, nil).Code)
		require.GreaterOrEqual(t, c.do(http.MethodPost, pay, way, nil).Code, 400, "staff send the link")
		_, page := buyer.tell(pay, url.Values{"way": {fmt.Sprint(foreign)}})
		require.Contains(t, page, "no longer available", "the shop of another company")

		first := buyer.do(http.MethodPost, pay, way, nil)
		require.Equal(t, http.StatusSeeOther, first.Code)
		order := f.text(`SELECT provider_reference FROM payment_intents WHERE source_id=$1`, bill)
		require.Equal(t, f.text(`SELECT checkout_url FROM payment_intents WHERE source_id=$1`, bill), first.Header().Get("Location"))
		require.Equal(t, first.Header().Get("Location"), buyer.do(http.MethodPost, pay, way, nil).Header().Get("Location"), "asking twice leads to one payment")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM payment_intents WHERE source_id=$1`, bill))
		require.Equal(t, http.StatusAccepted, transfer(order, "150000.00", map[string]any{"transaction_status": "settlement", "payment_type": "bank_transfer"}))
		// The provider has the money, and the worker has not booked it yet.
		require.Equal(t, "POSTED 0.00", state(bill))
		require.Contains(t, list(buyer), "Payment received, being recorded")
		require.NotContains(t, list(buyer), pay)
		_, page = buyer.tell(pay, way)
		require.Contains(t, page, "has been received and is being recorded")
		for range 5 { // messages of before
			c.do(http.MethodGet, fmt.Sprintf("/finance/ar/invoices/%d", bill), nil, nil)
		}
		_, page = c.tell(fmt.Sprintf("/finance/ar/invoices/%d/pay-online", bill), url.Values{"connection_id": {fmt.Sprint(rupiah)}})
		require.Contains(t, page, "has been received and is being recorded")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM payment_intents WHERE source_id=$1`, bill))
		work()
		require.Equal(t, "PAID 150000.00", state(bill))
		require.NotContains(t, list(buyer), pay)

		f.exec(`UPDATE connector_connections SET status='disabled' WHERE company_id=$1`, company)
		defer f.exec(`UPDATE connector_connections SET status='healthy' WHERE company_id=$1`, company)
		invoice("IDR", "20")
		require.NotContains(t, list(buyer), "Bayar / Pay", "there is no way to pay")
	})
}
