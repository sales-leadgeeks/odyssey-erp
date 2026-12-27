//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payout"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// iris stands in for the payout service of Midtrans. Paths, fields and the header against doubles are those of the
// provider's own client, github.com/midtrans/midtrans-go/iris v1.3.8.
type iris struct {
	t       *testing.T
	mu      sync.Mutex
	payouts map[string]map[string]any // by reference_no
	keys    map[string]string         // idempotency key to reference_no
	mode    string                    // what goes wrong with the next payouts
	hidden  bool                      // the service cannot be reached
	calls   int
}

func (g *iris) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	require.Equal(g.t, "app.sandbox.midtrans.com", req.URL.Host, "never the place where money is real")
	if g.hidden {
		return nil, errors.New("connection refused")
	}
	key, _, _ := req.BasicAuth()
	status, answer := http.StatusOK, any(map[string]any{})
	switch path := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/iris/api/v1"); {
	case key != "IRIS-suite":
		status, answer = http.StatusUnauthorized, map[string]any{"error_message": "Access denied"}
	case path == "GET /ping":
		answer = "pong"
	case path == "POST /payouts":
		var body struct {
			Payouts []map[string]any `json:"payouts"`
		}
		require.NoError(g.t, json.NewDecoder(req.Body).Decode(&body))
		once := req.Header.Get("X-Idempotency-Key")
		require.NotEmpty(g.t, once)
		require.Len(g.t, body.Payouts, 1)
		if g.mode == "refuse" {
			status, answer = http.StatusBadRequest, map[string]any{"error_message": "An error occurred when creating payouts", "errors": map[string]any{"0": []string{"Beneficiary bank is invalid"}}}
			break
		}
		if g.mode == "busy" {
			status, answer = http.StatusTooManyRequests, map[string]any{"error_message": "try later"}
			break
		}
		number := g.keys[once]
		if number == "" {
			number = fmt.Sprintf("PO%d", len(g.payouts)+1)
			payout := body.Payouts[0]
			payout["reference_no"], payout["status"], payout["created_at"], payout["updated_at"] = number, "queued", "2020-01-01T00:00:00Z", ""
			g.payouts[number], g.keys[once] = payout, number
		}
		switch g.mode {
		case "lost":
			return nil, errors.New("connection reset by peer")
		case "garbage":
			answer = "<html>"
		default:
			status, answer = http.StatusCreated, map[string]any{"payouts": []map[string]any{{"status": "queued", "reference_no": number}}}
		}
	case path == "POST /payouts/reject":
		var body struct {
			Numbers []string `json:"reference_nos"`
			Reason  string   `json:"reject_reason"`
		}
		require.NoError(g.t, json.NewDecoder(req.Body).Decode(&body))
		require.NotEmpty(g.t, body.Reason)
		for _, number := range body.Numbers {
			if g.payouts[number]["status"] != "queued" {
				status, answer = http.StatusBadRequest, map[string]any{"error_message": "Payout is processed"}
				break
			}
			g.payouts[number]["status"], answer = "rejected", map[string]any{"status": "ok"}
		}
	case strings.HasPrefix(path, "GET /payouts/"):
		payout, known := g.payouts[strings.TrimPrefix(path, "GET /payouts/")]
		if status, answer = http.StatusOK, payout; !known {
			status, answer = http.StatusNotFound, map[string]any{"error_message": "Payout not found"}
		}
	default:
		g.t.Errorf("unexpected request to the provider: %s", path)
	}
	w := httptest.NewRecorder()
	w.WriteHeader(status)
	if text, ok := answer.(string); ok {
		_, _ = io.WriteString(w, text)
	} else {
		require.NoError(g.t, json.NewEncoder(w).Encode(answer))
	}
	return w.Result(), nil
}

// becomes sets what a payout of an invoice has come to.
func (g *iris) becomes(number, status string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	require.Contains(g.t, g.payouts, number)
	g.payouts[number]["status"], g.payouts[number]["updated_at"] = status, shared.BusinessToday().Format("2006-01-02")+"T05:00:00Z"
}

// TestSuppliersArePaidThroughAProvider takes batches from the button to the books: with the server, the worker's parts,
// and a stand-in for the provider that also fails in the ways that matter.
func TestSuppliersArePaidThroughAProvider(t *testing.T) {
	gate := &iris{t: t, payouts: map[string]map[string]any{}, keys: map[string]string{}}
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: gate} }
	t.Cleanup(func() { providerClient = client })
	w := newWithheldFor(t, "full")
	elsewhere, _, _ := w.httpSuite.company("B")
	person := func(name string, company int64, duties ...string) *sweepClient {
		w.httpSuite.user(name, company, append(duties, "finance.payment.view")...)
		return w.signIn(name)
	}
	all := []string{"finance.payment.propose", "finance.payment.approve", "finance.payment.export", "finance.payment.execute"}
	proposer, approver, sender := person("proposer", w.company, all...), person("approver", w.company, append(all, "finance.automation.manage")...), person("sender", w.company, append(all, shared.PermOrgEdit, shared.PermOrgView)...)
	viewer, stranger := person("viewer", w.company), person("stranger", elsewhere, all...)
	press := func(c *sweepClient, path string, form url.Values, want string) string {
		t.Helper()
		_, said := c.tell(path, form)
		require.Contains(t, said, want)
		return said
	}
	page := func(c *sweepClient, path string) string { return c.do(http.MethodGet, path, nil, nil).Body.String() }

	// What the worker does, with the same parts.
	quiet := slog.New(slog.DiscardHandler)
	vault, err := shared.NewVault()
	require.NoError(t, err)
	outbox := automation.NewOutboxRepository(w.pool)
	desk := func(name string) (*automation.Dispatcher, *payments.Watcher) {
		dispatcher := automation.NewDispatcher(outbox, name, quiet)
		watcher, err := payout.New(w.pool, connectors.NewRepository(w.pool), treasury.NewPGRepository(w.pool), payout.Options{Providers: connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false)}}, quiet).Work(dispatcher)
		require.NoError(t, err)
		return dispatcher, watcher
	}
	dispatcher, watcher := desk("one")
	second, _ := desk("two")
	send := func() {
		w.exec(`UPDATE finance_automation_outbox SET available_at=NOW() WHERE status='PENDING' AND available_at<NOW()+INTERVAL '10 minutes'`)
		_ = dispatcher.DispatchFinanceAutomation(t.Context(), 100)
	}
	look := func() {
		t.Helper()
		w.exec(`UPDATE payment_executions SET looked_at=NULL,updated_at=NOW()-INTERVAL '1 hour'`)
		require.NoError(t, watcher.Look(t.Context()))
	}

	// The provider is connected on the page of integrations, and chosen in the rules.
	press(sender, "/settings/integrations", url.Values{"provider": {"midtrans_iris"}, "name": {"Iris"}, "secret": {`{"api_key":"IRIS-wrong"}`}}, "Iris")
	connection := w.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, w.company)
	status := fmt.Sprintf("/settings/integrations/%d/status", connection)
	sender.tell(status, url.Values{"status": {"healthy"}})
	require.Equal(t, "action_required payout", w.text(`SELECT status||' '||type FROM connector_connections WHERE id=$1`, connection))
	press(sender, "/settings/integrations", url.Values{"provider": {"midtrans_iris"}, "name": {"Real money"}, "secret": {`{"api_key":"IRIS-suite","is_prod":true}`}}, "Real money")
	sender.tell(fmt.Sprintf("/settings/integrations/%d/status", w.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, w.company)), url.Values{"status": {"healthy"}})
	require.EqualValues(t, 0, w.id(`SELECT COUNT(*) FROM connector_connections WHERE company_id=$1 AND status='healthy'`, w.company), "a copy of a company keeps its money")
	press(sender, "/settings/integrations", url.Values{"provider": {"midtrans_iris"}, "name": {"Iris"}, "secret": {`{"api_key":"IRIS-suite"}`}}, "Iris")
	connection = w.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, w.company)
	sender.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {"healthy"}})
	require.Equal(t, "healthy", w.text(`SELECT status||COALESCE(last_error,'') FROM connector_connections WHERE id=$1`, connection))

	bank := w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "BANK"+w.suffix[8:])
	source := w.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Operasional',$2,'IDR',$3) RETURNING id`, w.company, "7"+w.suffix, bank)
	account := w.id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,routing_number,holder,currency,effective_from,verification_status,hold_payments,created_by,approved_by) VALUES($1,$2,'Bank Satu','0012345','bca','Pemasok Jaya','IDR','2020-01-01','VERIFIED',FALSE,$3,$3) RETURNING id`, w.company, w.supplier, w.user)
	hold := fmt.Sprintf("/finance/treasury/bank-accounts/%d", account)
	why := url.Values{"reason": {"Periksa"}}
	// batch proposes invoices with their amounts and has them approved. It returns the page.
	batch := func(rows ...any) string {
		t.Helper()
		form := url.Values{"currency": {"IDR"}, "source_bank_account_id": {fmt.Sprint(source)}}
		for i := 0; i < len(rows); i += 2 {
			id := fmt.Sprint(rows[i])
			form.Add("invoice_id", id)
			form.Set("account_"+id, fmt.Sprint(account))
			form.Set("amount_"+id, fmt.Sprint(rows[i+1]))
		}
		press(proposer, "/finance/treasury/batches", form, fmt.Sprintf("%d payments added", len(rows)/2))
		path := fmt.Sprintf("/finance/treasury/batches/%d", w.id(`SELECT MAX(id) FROM treasury_payment_batches WHERE company_id=$1`, w.company))
		press(proposer, path+"/submit", nil, "waits for approval")
		press(approver, path+"/approve", nil, "The batch is approved")
		return path
	}
	through := url.Values{"connection_id": {fmt.Sprint(connection)}}
	released := func(path string) {
		t.Helper()
		press(sender, path+"/execute", through, "The payments are being sent")
	}
	item := func(invoice int64) string {
		return w.text(`SELECT '/items/'||MAX(id) FROM treasury_payment_batch_items WHERE ap_invoice_id=$1`, invoice)
	}
	// state is that of the payment, of its line, of the batch, and of the invoice.
	state := func(invoice int64) string {
		return w.text(`SELECT COALESCE(e.state,'-')||' '||t.status||' '||b.status||' '||i.status FROM treasury_payment_batch_items t JOIN treasury_payment_batches b ON b.id=t.batch_id JOIN ap_invoices i ON i.id=t.ap_invoice_id LEFT JOIN payment_executions e ON e.company_id=b.company_id AND e.object_id='treasury-batch-'||b.id||'-item-'||t.id WHERE t.ap_invoice_id=$1 ORDER BY t.id DESC LIMIT 1`, invoice)
	}
	number := func(invoice int64) string {
		return w.text(`SELECT COALESCE(e.payload->'Submission'->'Reference'->>'ObjectID','') FROM treasury_payment_batch_items t JOIN payment_executions e ON e.object_id='treasury-batch-'||t.batch_id||'-item-'||t.id WHERE t.ap_invoice_id=$1 ORDER BY t.id DESC LIMIT 1`, invoice)
	}
	sent := func() int { return len(gate.payouts) }

	first, other := w.bill("IDR", "1000000", "110000", w.kind), w.bill("IDR", "500000", "0", 0)
	path := batch(first, 1090000, other, 500000)
	require.NotContains(t, page(sender, path), "/execute", "the company has not decided for a provider")
	press(sender, path+"/execute", through, "does not send batches through a payment provider")
	rules := "/finance/treasury/rules"
	form, _ := formTo(t, page(approver, rules), rules)
	form.Set("through_provider", "1")
	press(approver, rules, form, "")
	require.Equal(t, "true", w.text(`SELECT payment_execution_enabled::text FROM finance_automation_settings WHERE company_id=$1`, w.company))

	// Who may send it: neither the one who proposed it, nor the one who approved it, nor somebody else's company.
	require.Contains(t, page(sender, path), "Iris (midtrans_iris)")
	require.NotContains(t, page(viewer, path), "/execute")
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, path+"/execute", through, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+"/execute", nil, nil).Code)
	for _, c := range []*sweepClient{proposer, approver} {
		press(c, path+"/execute", through, "ask somebody else")
	}
	theirs := w.id(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'payout','midtrans_iris','x','x','healthy') RETURNING id`, elsewhere)
	require.Equal(t, http.StatusBadRequest, sender.do(http.MethodPost, path+"/execute", url.Values{"connection_id": {fmt.Sprint(theirs)}}, nil).Code)

	released(path)
	require.Equal(t, 0, sent(), "the worker sends")
	send()
	require.Equal(t, 2, sent())
	require.Equal(t, "SUBMITTED ACTIVE PROCESSING POSTED", state(first))
	out := gate.payouts[number(first)]
	require.Equal(t, []any{"Pemasok Jaya", "0012345", "bca", "1090000.00"}, []any{out["beneficiary_name"], out["beneficiary_account"], out["beneficiary_bank"], out["amount"]})
	require.Contains(t, page(viewer, path), "Accepted, not paid yet")
	require.Contains(t, page(viewer, path), number(first))
	gate.becomes(number(first), "processed")
	look()
	require.Equal(t, "SUBMITTED ACTIVE PROCESSING POSTED", state(first))

	// One is paid, even though the account was put on hold after the money had left; the other is refused by the bank.
	press(approver, hold+"/hold", why, "are on hold")
	gate.becomes(number(first), "completed")
	gate.becomes(number(other), "failed")
	look()
	press(approver, hold+"/release", why, "may go on")
	require.Equal(t, "SETTLED SETTLED SETTLED PAID", state(first))
	require.Equal(t, "FAILED FAILED SETTLED POSTED", state(other))
	require.Equal(t, "PAID 1110000.00 20000.00", w.state(first))
	require.EqualValues(t, -1090000, w.balance(bank))
	require.Equal(t, shared.BusinessToday().Format("2006-01-02"), w.text(`SELECT MAX(paid_at)::date::text FROM ap_payments WHERE ap_invoice_id=$1`, first), "the day of the payment, not of its order")
	calls := gate.calls
	look()
	send()
	require.Equal(t, calls, gate.calls, "nothing is on its way")
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM ap_payments WHERE ap_invoice_id=$1`, first))
	require.Contains(t, page(viewer, path), "Not paid")

	// What failed is paid with another batch. The answer to it gets lost: nobody knows whether it arrived.
	path = batch(other, 500000)
	released(path)
	gate.mode = "lost"
	send()
	gate.mode = ""
	require.Equal(t, "AMBIGUOUS ACTIVE PROCESSING POSTED", state(other))
	require.Equal(t, 3, sent())
	press(sender, path+"/execute", nil, "")
	w.exec(`UPDATE finance_automation_outbox SET status='PENDING',dead_lettered_at=NULL WHERE company_id=$1 AND status='DEAD_LETTERED'`, w.company) // as if the worker had stopped in the middle
	send()
	look()
	require.Equal(t, 3, sent(), "it is not sent once more")
	require.Equal(t, "AMBIGUOUS ACTIVE PROCESSING POSTED", state(other))
	require.Contains(t, page(sender, path), "Unclear whether it arrived")
	require.NotContains(t, page(sender, path), "/absent", "they sent it")
	press(sender, path+item(other)+"/stop", nil, "Look for this payment at the provider first")
	press(sender, path+item(other)+"/found", url.Values{"number": {"PO1"}}, "At the provider this number is another payment")
	press(sender, path+item(other)+"/found", url.Values{"number": {"PO99"}}, "The provider does not know this number")
	press(sender, path+item(other)+"/found", nil, "Enter the number of the payment")
	press(sender, path+item(other)+"/absent", nil, "Ask somebody else to look at the provider")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+item(other)+"/absent", nil, nil).Code)
	require.Equal(t, http.StatusNotFound, sender.do(http.MethodPost, path+item(first)+"/found", url.Values{"number": {"PO3"}}, nil).Code, "a payment of another batch")
	press(sender, path+item(other)+"/found", url.Values{"number": {"PO3"}}, "The number is recorded")
	require.Equal(t, "SUBMITTED ACTIVE PROCESSING POSTED", state(other))
	gate.becomes("PO3", "completed")
	look()
	require.Equal(t, "SETTLED SETTLED SETTLED PAID", state(other))
	require.EqualValues(t, -1590000, w.balance(bank))

	// The same, but the provider does not have it: somebody else looked, and it can be paid again.
	third := w.bill("IDR", "300000", "0", 0)
	path = batch(third, 300000)
	released(path)
	gate.mode = "garbage"
	send()
	gate.mode = ""
	require.Equal(t, "AMBIGUOUS ACTIVE PROCESSING POSTED", state(third))
	require.Contains(t, page(approver, path), "/absent")
	press(approver, path+item(third)+"/absent", nil, "This payment may still be on its way to the provider")
	look() // an hour later
	press(approver, path+item(third)+"/absent", nil, "can be paid again")
	require.Equal(t, "CANCELLED FAILED CANCELLED POSTED", state(third))

	// The account is put on hold before the worker comes to it.
	path = batch(third, 300000)
	released(path)
	press(approver, hold+"/hold", why, "are on hold")
	before := sent()
	send()
	look()
	require.Equal(t, before, sent())
	require.Equal(t, "FAILED FAILED CANCELLED POSTED", state(third))
	require.Contains(t, page(viewer, path), "is on hold, closed, or not approved")
	press(approver, hold+"/release", why, "may go on")

	// So does switching off the connection.
	path = batch(third, 300000)
	released(path)
	sender.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {"disabled"}})
	send()
	look()
	require.Equal(t, before, sent())
	require.Equal(t, "FAILED FAILED CANCELLED POSTED", state(third))
	require.Contains(t, page(viewer, path), "the connection to the provider is switched off")
	sender.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {"healthy"}})

	// The provider takes it, and the program cannot keep that. Nobody knows of it but the provider, and it is not lost.
	path = batch(third, 300000)
	released(path)
	w.exec(`CREATE FUNCTION suite_refuses() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$; CREATE TRIGGER suite_refuses BEFORE UPDATE ON payment_executions FOR EACH ROW WHEN (NEW.state='SUBMITTED') EXECUTE FUNCTION suite_refuses()`)
	send()
	w.exec(`DROP TRIGGER suite_refuses ON payment_executions; DROP FUNCTION suite_refuses`)
	require.Equal(t, before+1, sent())
	look()
	require.Equal(t, "AMBIGUOUS ACTIVE PROCESSING POSTED", state(third))
	lost := fmt.Sprintf("PO%d", sent())
	require.Contains(t, w.text(`SELECT last_error FROM finance_automation_outbox WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, w.company), "accepted as "+lost)
	press(sender, path+item(third)+"/found", url.Values{"number": {lost}}, "The number is recorded")
	press(sender, path+item(third)+"/stop", nil, "The payment is stopped")
	before = sent()

	// The bank closes before the worker comes to it: it waits, and that uses up no attempt.
	path = batch(third, 300000)
	released(path)
	w.exec(`UPDATE treasury_payment_policies SET cut_off_time='00:00' WHERE company_id=$1`, w.company)
	w.exec(`INSERT INTO treasury_payment_policies(company_id,cut_off_time) VALUES($1,'00:00') ON CONFLICT (company_id) DO UPDATE SET cut_off_time='00:00'`, w.company)
	send()
	require.Equal(t, before, sent())
	require.Equal(t, "PENDING 0", w.text(`SELECT status||' '||attempts FROM finance_automation_outbox WHERE company_id=$1 ORDER BY id DESC LIMIT 1`, w.company))
	require.Contains(t, page(viewer, path), "Not sent yet")
	w.exec(`UPDATE treasury_payment_policies SET cut_off_time=NULL WHERE company_id=$1`, w.company)
	w.exec(`UPDATE finance_automation_outbox SET available_at=NOW() WHERE company_id=$1 AND status='PENDING'`, w.company)

	// The provider is busy, then it cannot be reached for so long that the worker gives up. Somebody sends it again.
	gate.mode = "busy"
	send()
	gate.mode, gate.hidden = "", true
	require.Equal(t, "APPROVED ACTIVE PROCESSING POSTED", state(third))
	require.NotContains(t, page(sender, path), "Send again what has not gone out")
	for range 10 {
		send()
	}
	gate.hidden = false
	require.Contains(t, page(sender, path), "Send again what has not gone out")
	helper := person("helper", w.company, all...)
	press(helper, path+"/execute", nil, "The payments are being sent")
	send()
	require.Equal(t, before+1, sent())
	require.Equal(t, "helper", w.text(`SELECT u.name FROM payment_executions e JOIN users u ON u.id=(e.payload->>'ExecutorID')::bigint WHERE e.company_id=$1 ORDER BY e.id DESC LIMIT 1`, w.company), "whoever sent it again")
	require.Equal(t, "SUBMITTED ACTIVE PROCESSING POSTED", state(third))

	// While the provider has not made it, it can be stopped. What it refuses at once is not paid either.
	press(sender, path+item(third)+"/stop", nil, "The payment is stopped")
	require.Equal(t, "CANCELLED FAILED CANCELLED POSTED", state(third))
	require.Equal(t, "rejected", gate.payouts[fmt.Sprintf("PO%d", sent())]["status"])
	path = batch(third, 300000)
	released(path)
	gate.mode = "refuse"
	send()
	gate.mode = ""
	require.Equal(t, "FAILED ACTIVE PROCESSING POSTED", state(third))
	look()
	require.Equal(t, "FAILED FAILED CANCELLED POSTED", state(third))

	// Stopping and sending at the same moment, and two workers: it goes out once or not at all.
	for range 6 {
		path = batch(third, 300000)
		released(path)
		before = sent()
		var both sync.WaitGroup
		both.Add(3)
		go func() { defer both.Done(); _ = dispatcher.DispatchFinanceAutomation(t.Context(), 100) }()
		go func() { defer both.Done(); _ = second.DispatchFinanceAutomation(t.Context(), 100) }()
		go func() { defer both.Done(); sender.tell(path+item(third)+"/stop", nil) }()
		both.Wait()
		send()
		require.LessOrEqual(t, sent(), before+1)
		switch now := state(third); now {
		case "CANCELLED FAILED CANCELLED POSTED":
			if sent() > before {
				require.Equal(t, "rejected", gate.payouts[fmt.Sprintf("PO%d", sent())]["status"])
			}
		case "SUBMITTED ACTIVE PROCESSING POSTED":
			require.Equal(t, before+1, sent())
			press(sender, path+item(third)+"/stop", nil, "The payment is stopped")
		default:
			t.Fatalf("state %s", now)
		}
	}

	// It pays a part, which is booked once. The books of the bank account are not in order at first. The rest never comes.
	path = batch(third, 300000)
	released(path)
	send()
	// toGo is what the forecast expects to pay for the batch and its invoice.
	toGo := func() float64 {
		t.Helper()
		today := shared.BusinessToday()
		reading, err := forecasting.NewBooks(w.pool).Read(t.Context(), w.company, 0, today, today.AddDate(0, 3, 0))
		require.NoError(t, err)
		sum := 0.0
		for _, flow := range reading.Flows {
			if "/finance/treasury/batches/"+strings.TrimPrefix(flow.SourceRef, "payment-batch:") == path || flow.SourceRef == fmt.Sprint("ap-invoice:", third) {
				sum += fx.MustDecimal(flow.Amount.Amount.String()).Float64()
			}
		}
		return sum
	}
	require.EqualValues(t, -300000, toGo())
	part := number(third)
	gate.payouts[part]["amount"] = "100000.00"
	gate.becomes(part, "completed")
	w.exec(`UPDATE bank_accounts SET is_active=FALSE WHERE id=$1`, source)
	look()
	require.Equal(t, "SUBMITTED ACTIVE PROCESSING POSTED", state(third))
	require.EqualValues(t, 1, w.id(`SELECT COUNT(*) FROM payment_settlement_results WHERE company_id=$1 AND state='PARTIALLY_SETTLED' AND NOT effect_applied`, w.company))
	press(sender, path+item(third)+"/stop", nil, "The provider has paid, and the payment is not booked yet")
	w.exec(`UPDATE bank_accounts SET is_active=TRUE WHERE id=$1`, source)
	look()
	look()
	require.Equal(t, "PARTIALLY_SETTLED ACTIVE PROCESSING POSTED", state(third))
	require.Equal(t, "POSTED 100000.00 0.00", w.state(third))
	require.Contains(t, page(approver, path), "Paid in part")
	gate.payouts[part]["amount"] = "150000.00" // the provider gives totals
	look()
	require.Equal(t, "POSTED 150000.00 0.00", w.state(third))
	require.EqualValues(t, -150000, toGo(), "the half that was paid has left the bank account")
	gate.payouts[part]["amount"] = "160000.00"
	press(approver, path+item(third)+"/absent", nil, "The provider has paid, and the payment is not booked yet")
	gate.payouts[part]["amount"] = "150000.00"
	press(approver, path+item(third)+"/absent", nil, "what is left of the invoice can be paid again")
	require.Equal(t, "CANCELLED SETTLED SETTLED POSTED", state(third))
	require.Contains(t, page(proposer, "/finance/treasury/batches/new"), `value="150000"`)

	// The schema goes back and forward again with payments in it, and the worker goes on.
	for _, step := range []string{"000282_revalued_cents.down", "000233_payment_bank_accounts.down", "000229_payment_results.down", "000229_payment_results.up", "000233_payment_bank_accounts.up", "000282_revalued_cents.up"} {
		migration, err := os.ReadFile("../../migrations/" + step + ".sql")
		require.NoError(t, err)
		w.exec(string(migration))
	}
	look()

	// The bank sends money back that had arrived: with the evidence of a person, everything is as before the payment.
	paid := w.id(`SELECT MAX(id) FROM ap_payments WHERE ap_invoice_id=$1`, first)
	back := fmt.Sprintf("/finance/ap/payment-reversals/%d", paid)
	require.Contains(t, page(w.clerk, back), "has sent the money back")
	w.clerk.quiet()
	press(w.clerk, back, url.Values{"reason": {"Rekening tujuan ditutup"}}, "the money has to come back through it")
	press(w.clerk, back, url.Values{"reason": {"Rekening tujuan ditutup"}, "returned": {"1"}}, "The payment was reversed")
	require.Equal(t, "POSTED 0.00 0.00", w.state(first))
	require.EqualValues(t, -650000, w.balance(bank))
	require.EqualValues(t, -650000, w.id(`SELECT SUM(amount)::bigint FROM bank_transactions WHERE bank_account_id=$1`, source), "the statement will show both")
	require.EqualValues(t, 0, w.id(`SELECT COUNT(*) FROM bank_transactions WHERE bank_account_id=$1 AND gl_journal_id IS NULL`, source))
	require.Contains(t, w.books(), "tax 0;")

	// What the provider charged for sending it stays paid.
	fourth, charges := w.bill("IDR", "200000", "0", 0), w.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EXPENSE') RETURNING id`, "FEE"+w.suffix[8:])
	w.exec(`DELETE FROM account_mappings WHERE module='AP' AND key='ap.payment.fee'`)
	w.mapping("AP", "ap.payment.fee", charges)
	batch(fourth, 200000)
	result := payments.SettlementResult{CompanyID: w.company, ResultID: "fee" + w.suffix, Status: payments.ResultStatusSettled, State: payments.StateSettled, SettledAt: shared.BusinessToday(),
		InstructionReference: automation.ExternalReference{Connection: automation.ConnectionRef{CompanyID: w.company, ConnectionID: connection, Provider: "midtrans_iris"}, ObjectType: "treasury_payment_item", ObjectID: w.text(`SELECT 'treasury-batch-'||batch_id||'-item-'||id FROM treasury_payment_batch_items WHERE ap_invoice_id=$1`, fourth)},
		SettledAmount:        automation.ExactAmount{Amount: accountingmoney.Must("200000.00", 2), Currency: "IDR"}, ProviderFee: automation.ExactAmount{Amount: accountingmoney.Must("4000.00", 2), Currency: "IDR"}}
	_, err = payments.NewPostgresSettlementEffectsWithApplier(w.pool, treasury.NewTreasurySettlementEffects()).ApplySettlementEffects(t.Context(), payments.SettlementEffectRequest{CompanyID: w.company, EffectKey: result.ResultID, ActorID: w.user, Result: result})
	require.NoError(t, err)
	require.EqualValues(t, -854000, w.balance(bank))
	w.clerk.quiet()
	press(w.clerk, fmt.Sprintf("/finance/ap/payment-reversals/%d", w.id(`SELECT MAX(id) FROM ap_payments WHERE ap_invoice_id=$1`, fourth)), url.Values{"reason": {"Kembali"}, "returned": {"1"}}, "The payment was reversed")
	require.EqualValues(t, -654000, w.balance(bank))
	require.EqualValues(t, 4000, w.balance(charges))

	// People are told once about what needs them.
	notices := &noticeList{}
	scan := payments.NewPaymentRecoveryScanner(payments.NewPaymentRecoveryRepository(w.pool), notices, nil)
	w.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,$2,id FROM roles WHERE LOWER(name)='finance manager' ON CONFLICT DO NOTHING`, w.company, w.user)
	_, err = scan.Scan(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, notices.sent)
	require.True(t, slices.ContainsFunc(notices.sent, func(m notifications.Message) bool { return strings.Contains(m.URL, "/finance/treasury/batches/") }))
}

type noticeList struct{ sent []notifications.Message }

func (n *noticeList) Dispatch(_ context.Context, message notifications.Message) error {
	n.sent = append(n.sent, message)
	return nil
}
