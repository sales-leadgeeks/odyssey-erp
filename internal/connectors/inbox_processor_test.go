package connectors_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtrans"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/mockpay"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestWebhookAnswersSayWhatToDo: a provider that is told "bad request" does not come back, so
// that is only said of what it sent, and not of what failed here.
func TestWebhookAnswersSayWhatToDo(t *testing.T) {
	registry := connectors.NewRegistry()
	registry.Register("mockpay", mockpay.NewAdapter(slog.New(slog.DiscardHandler)))
	signed := http.Header{"X-Provider-Signature": {"signature"}, "X-Provider-Event-Id": {"evt_1"}}
	payload := `{"order_id":"inv-1-a","amount":"5.00","currency":"IDR"}`
	healthy := connectors.Connection{ID: 1, CompanyID: 1, Provider: "mockpay", Status: connectors.StatusHealthy}
	disabled := healthy
	disabled.Status = connectors.StatusDisabled
	for name, test := range map[string]struct {
		repo   paymentInboxFake
		header http.Header
		body   string
		want   int
	}{
		"accepted":             {paymentInboxFake{connection: healthy}, signed, payload, http.StatusAccepted},
		"unknown connection":   {paymentInboxFake{connectionErr: pgx.ErrNoRows}, signed, payload, http.StatusNotFound},
		"not signed":           {paymentInboxFake{connection: healthy}, nil, payload, http.StatusUnauthorized},
		"not signed, disabled": {paymentInboxFake{connection: disabled}, nil, payload, http.StatusUnauthorized},
		"disabled":             {paymentInboxFake{connection: disabled}, signed, payload, http.StatusServiceUnavailable},
		"unreadable":           {paymentInboxFake{connection: healthy}, signed, "{", http.StatusBadRequest},
		"database is down":     {paymentInboxFake{connectionErr: errors.New("connection refused")}, signed, payload, http.StatusInternalServerError},
		"nothing was stored":   {paymentInboxFake{connection: healthy, applyErr: errors.New("deadlock")}, signed, payload, http.StatusInternalServerError},
		"refund too early":     {paymentInboxFake{connection: healthy, applyErr: connectors.ErrRefundBeforePayment}, signed, payload, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			r := chi.NewRouter()
			connectors.NewWebhookHandler(connectors.NewInboxProcessor(&test.repo, registry, slog.New(slog.DiscardHandler))).MountRoutes(r)
			req := httptest.NewRequest(http.MethodPost, "/1/1", strings.NewReader(test.body))
			req.Header = test.header.Clone()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != test.want {
				t.Fatalf("answer = %d %s, want %d", w.Code, w.Body, test.want)
			}
		})
	}
}

func TestInboxProcessorDeduplicatesAndDoesNotRegressPaymentState(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", "test-master-key-for-inbox")
	vault, err := shared.NewVault()
	if err != nil {
		t.Fatal(err)
	}
	const serverKey = "SB-Mid-server-inbox"
	conn := connectors.Connection{ID: 9, CompanyID: 42, Provider: "midtrans", Type: "payment", Name: "sandbox"}
	if err := conn.SetCredentials(vault, serverKey); err != nil {
		t.Fatal(err)
	}
	repo := &paymentInboxFake{connection: conn, status: connectors.PaymentStatusPending}
	var answer []byte // of Midtrans, when it is asked about the notice
	registry := connectors.NewRegistry()
	registry.Register("midtrans", midtrans.NewAdapter(slog.New(slog.NewTextHandler(ioDiscard{}, nil)), vault, connectors.ProviderOptions{HTTPClient: &http.Client{Transport: answerFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(answer)), Request: req}, nil
	})}}))
	processor := connectors.NewInboxProcessor(repo, registry, slog.Default())

	settledAt := time.Date(2026, 8, 10, 8, 0, 0, 0, time.UTC)
	settled := inboxCallback("inv-9-1", "settlement", "txn-9", "100000.00", settledAt, serverKey)
	answer = settled
	if err := processor.ProcessWebhook(context.Background(), conn.ID, conn.CompanyID, nil, settled); err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessWebhook(context.Background(), conn.ID, conn.CompanyID, nil, settled); err != nil {
		t.Fatal(err)
	}

	stale := inboxCallback("inv-9-1", "authorize", "txn-9", "100000.00", settledAt.Add(-time.Minute), serverKey)
	answer = stale
	if err := processor.ProcessWebhook(context.Background(), conn.ID, conn.CompanyID, nil, stale); err != nil {
		t.Fatal(err)
	}
	if repo.status != connectors.PaymentStatusSettled || repo.applied != 1 {
		t.Fatalf("payment state = %s, applied=%d", repo.status, repo.applied)
	}
	if len(repo.canonical) != 2 {
		t.Fatalf("canonical events = %d, want the first event plus the auditable stale event", len(repo.canonical))
	}
}

type answerFunc func(*http.Request) (*http.Response, error)

func (f answerFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

type paymentInboxFake struct {
	connection    connectors.Connection
	connectionErr error
	applyErr      error
	status        connectors.PaymentStatus
	lastEvent     time.Time
	applied       int
	inbox         map[string]connectors.InboxEvent
	canonical     []*connectors.CanonicalEvent
}

func (f *paymentInboxFake) GetConnection(context.Context, int64, int64) (connectors.Connection, error) {
	return f.connection, f.connectionErr
}

func (f *paymentInboxFake) InsertInboxEvent(_ context.Context, input connectors.InboxEventInput) (connectors.InboxEvent, error) {
	if f.inbox == nil {
		f.inbox = make(map[string]connectors.InboxEvent)
	}
	if existing, ok := f.inbox[input.ProviderEventID]; ok {
		return existing, nil
	}
	event := connectors.InboxEvent{ID: int64(len(f.inbox) + 1), CompanyID: input.CompanyID, ConnectionID: input.ConnectionID, ProviderEventID: input.ProviderEventID, RawPayload: input.RawPayload}
	f.inbox[input.ProviderEventID] = event
	return event, nil
}

// ApplyWebhook does what the database does, without the news for other modules.
func (f *paymentInboxFake) ApplyWebhook(_ context.Context, inbox connectors.InboxEvent, events []*connectors.CanonicalEvent) error {
	if f.applyErr != nil {
		return f.applyErr
	}
	f.canonical = append(f.canonical, events...)
	for _, event := range events {
		result, err := connectors.ApplyPaymentTransition(f.status, f.lastEvent, connectors.PaymentEvent{EventType: event.EventType, ProviderEventID: inbox.ProviderEventID, OccurredAt: event.EventTime})
		if err != nil {
			return err
		}
		if result.Applied {
			f.status, f.lastEvent = result.ToStatus, event.EventTime
			f.applied++
		}
	}
	inbox.Processed = true
	f.inbox[inbox.ProviderEventID] = inbox
	return nil
}

func inboxCallback(orderID, status, transactionID, grossAmount string, occurredAt time.Time, serverKey string) []byte {
	values := map[string]string{
		"order_id":           orderID,
		"transaction_id":     transactionID,
		"gross_amount":       grossAmount,
		"status_code":        "200",
		"transaction_status": status,
		"transaction_time":   occurredAt.In(time.FixedZone("WIB", 7*60*60)).Format("2006-01-02 15:04:05"),
	}
	sum := sha512.Sum512([]byte(orderID + "200" + grossAmount + serverKey))
	values["signature_key"] = hex.EncodeToString(sum[:])
	payload, _ := json.Marshal(values)
	return payload
}

var _ connectors.InboxRepository = (*paymentInboxFake)(nil)

// TestStorable: what the database does not take is left out, and everything else stays as it was.
func TestStorable(t *testing.T) {
	for payload, want := range map[string]string{
		`{"a": "x", "n": 820982911946154508}`:                                `{"a": "x", "n": 820982911946154508}`,
		`{"a":"x\u0000y","\u0000b":[{"c":"\u0000"}],"n":820982911946154508}`: `{"a":"xy","b":[{"c":""}],"n":820982911946154508}`,
		`{"a":"\\u0000 stays"}`:                                              `{"a":"\\u0000 stays"}`,
		`{"a":"\ud83d\ude00 \ud83d"}`:                                        `{"a":"\ud83d\ude00 \ufffd"}`,
		`\u0000 is no JSON`:                                                  `\u0000 is no JSON`,
	} {
		got := connectors.Storable([]byte(payload))
		if string(got) != want && !reflect.DeepEqual(exactly(got), exactly([]byte(want))) {
			t.Errorf("%s became %s", payload, got)
		}
	}
}

// exactly reads JSON with its numbers as they are written.
func exactly(text []byte) (value any) {
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	_ = d.Decode(&value)
	return value
}
