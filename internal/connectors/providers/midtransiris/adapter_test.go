package midtransiris

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
)

// The provider's own client sends X-Idempotency-Key to this API (midtrans-go v1.3.8, httpclient.go).
func TestSubmitLookupCancelUsesStableReferencesAndExactAmount(t *testing.T) {
	var calls atomic.Int32
	adapter := testAdapter(false, testSecret, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if user, _, _ := r.BasicAuth(); user != "iris-test-key" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /iris/api/v1/payouts":
			var body struct{ Payouts []payout }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if want := (payout{"Budi", "1234", "bca", "10000.25", "e2e-42"}); len(body.Payouts) != 1 || body.Payouts[0] != want {
				t.Fatalf("payout payload = %+v", body)
			}
			if got := r.Header.Get("X-Idempotency-Key"); got != "item-42" {
				t.Fatalf("idempotency key = %q", got)
			}
			return fixtureResponse(r, http.StatusCreated, `{"payouts":[{"reference_no":"iris-99","status":"queued"}]}`), nil
		case "GET /iris/api/v1/payouts/iris-99":
			return fixtureResponse(r, http.StatusOK, `{"reference_no":"iris-99","status":"completed","amount":"10000.25","notes":"e2e 42","created_at":"2026-08-14T09:00:00Z","updated_at":"2026-08-15T09:00:00Z"}`), nil
		case "POST /iris/api/v1/payouts/reject":
			return fixtureResponse(r, http.StatusOK, `{"status":"ok"}`), nil
		default:
			return fixtureResponse(r, http.StatusNotFound, `{}`), nil
		}
	})
	ref, instruction := testConnection(), testInstruction("10000.25", "IDR")
	submission, err := adapter.Submit(context.Background(), ref, instruction)
	if err != nil {
		t.Fatal(err)
	}
	if submission.Reference.ObjectType != "midtrans_iris_payout" || submission.Reference.ObjectID != "iris-99" || submission.Status != "QUEUED" {
		t.Fatalf("submission = %+v", submission)
	}
	settlement, err := adapter.LookupWithInstruction(context.Background(), ref, instruction.Reference, submission.Reference)
	if err != nil {
		t.Fatal(err)
	}
	if settlement.Status != payments.SettlementStatusSettled || settlement.SettledAmount.Amount.String() != "10000.25" || settlement.SettledAmount.Currency != "IDR" || settlement.SettledAt.Day() != 15 {
		t.Fatalf("settlement = %+v", settlement)
	}
	cancel, err := adapter.CancelWithInstruction(context.Background(), ref, instruction.Reference, submission.Reference)
	if err != nil || cancel.Status != payments.SettlementStatusCancelled {
		t.Fatalf("cancel = %+v, %v", cancel, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("request count = %d", calls.Load())
	}
}

// TestWhatAnAnswerMeansForThePayment: only answers that say so count as a refusal. After any other one the money may be
// on its way.
func TestWhatAnAnswerMeansForThePayment(t *testing.T) {
	answers := map[string]automation.ErrorCategory{
		"400": automation.ErrorInvalidRequest, "422": automation.ErrorInvalidRequest,
		"401": automation.ErrorAuthentication, "403": automation.ErrorAuthentication, "429": automation.ErrorRateLimited,
		"302": automation.ErrorAmbiguous, "303": automation.ErrorAmbiguous, "307": automation.ErrorAmbiguous, "404": automation.ErrorAmbiguous, "408": automation.ErrorAmbiguous,
		"409": automation.ErrorAmbiguous, "499": automation.ErrorAmbiguous, "500": automation.ErrorAmbiguous, "503": automation.ErrorAmbiguous,
		"200 <html>": automation.ErrorAmbiguous, "200 {}": automation.ErrorAmbiguous, `201 {"payouts":[]}`: automation.ErrorAmbiguous, `201 {"payouts":[{"status":"queued"}]}`: automation.ErrorAmbiguous,
		"lost": automation.ErrorAmbiguous,
	}
	for given, want := range answers {
		var calls atomic.Int32
		adapter := testAdapter(false, testSecret, func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			if given == "lost" {
				return nil, errors.New("connection reset after request")
			}
			var status int
			_, _ = fmt.Sscanf(given, "%d", &status)
			_, body, _ := strings.Cut(given, " ")
			return fixtureResponse(r, status, body), nil
		})
		_, err := adapter.Submit(context.Background(), testConnection(), testInstruction("1", "IDR"))
		var said *automation.ProviderError
		if !errors.As(err, &said) || said.Category != want {
			t.Errorf("%s: %v, want %s", given, err, want)
		}
		if calls.Load() != 1 {
			t.Errorf("%s: %d requests", given, calls.Load())
		}
	}
}

// TestOnlyAPlainYesStopsAPayment: after anything else the provider may still pay.
func TestOnlyAPlainYesStopsAPayment(t *testing.T) {
	for answer, stopped := range map[string]bool{
		`200 {"status":"ok"}`: true, `200 {"status":"ok","errors":[]}`: true, `200 {}`: false, `200 {"error_message":"no","errors":["Payout is processed"]}`: false,
		`202 {"status":"processing"}`: false, `400 {"error_message":"no"}`: false, `200 {"status":"ok","errors":["Payout is processed"]}`: false,
	} {
		adapter := testAdapter(false, testSecret, func(r *http.Request) (*http.Response, error) {
			var status int
			_, _ = fmt.Sscanf(answer, "%d", &status)
			_, body, _ := strings.Cut(answer, " ")
			return fixtureResponse(r, status, body), nil
		})
		instruction := testInstruction("1", "IDR").Reference
		said, err := adapter.CancelWithInstruction(context.Background(), testConnection(), instruction, numbered(testConnection(), "PO1"))
		if (err == nil && said.Status == payments.SettlementStatusCancelled) != stopped {
			t.Errorf("%s: %+v, %v", answer, said, err)
		}
	}
}

// TestWhatIsNeverSent: these are refused before anything leaves, and say so.
func TestWhatIsNeverSent(t *testing.T) {
	adapter := testAdapter(false, testSecret, func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected provider request")
		return nil, nil
	})
	unnamed := testInstruction("1", "IDR")
	unnamed.BeneficiaryRef = "nobody"
	for want, instruction := range map[error]payments.Instruction{ErrUnsupportedCurrency: testInstruction("1", "USD"), ErrInvalidBeneficiary: unnamed} {
		_, err := adapter.Submit(context.Background(), testConnection(), instruction)
		var said *automation.ProviderError
		if !errors.Is(err, want) || !errors.As(err, &said) || said.Category != automation.ErrorInvalidRequest {
			t.Errorf("%v, want %v", err, want)
		}
	}
}

// TestKeysStayWhereTheyBelong: a key for real money works in production only, and there no other one does. Another server
// can be named in development only.
func TestKeysStayWhereTheyBelong(t *testing.T) {
	for _, c := range []struct {
		live, development bool
		secret            string
		want              error
		host              string
	}{
		{secret: `{"api_key":"k","is_prod":true}`, want: ErrProductionEndpointDisabled},
		{development: true, secret: `{"api_key":"k","is_prod":true,"base_url":"https://iris.test"}`, want: ErrProductionEndpointDisabled},
		{live: true, secret: `{"api_key":"k"}`, want: ErrInvalidCredentials},
		{secret: `{"api_key":"k","base_url":"https://app.midtrans.com/iris/api/v1"}`, want: ErrInvalidCredentials},
		{live: true, secret: `{"api_key":"k","is_prod":true,"base_url":"https://provider.example.test"}`, want: ErrInvalidCredentials},
		{secret: `{"client_id":"x","private_key_pem":"y"}`, want: ErrInvalidCredentials},
		{secret: `IRIS-key`, want: ErrInvalidCredentials},
		{secret: `{"api_key":"k"}`, host: "app.sandbox.midtrans.com"},
		{live: true, secret: `{"api_key":"k","is_prod":true}`, host: "app.midtrans.com"},
	} {
		host := ""
		adapter := testAdapter(c.live, c.secret, func(r *http.Request) (*http.Response, error) {
			host = r.URL.Host
			return fixtureResponse(r, http.StatusOK, "pong"), nil
		})
		adapter.options.ProviderOptions.DevelopmentMode = c.development
		adapter.options.ProviderOptions.AllowPlaintextCredentials = true
		err := adapter.ValidateConnection(context.Background(), testConnection())
		if !errors.Is(err, c.want) || host != c.host {
			t.Errorf("%s live=%v: %v at %q", c.secret, c.live, err, host)
		}
	}
}

func TestCredentialsAreNotAcceptedWithoutVaultOrExplicitTestMode(t *testing.T) {
	adapter := testAdapter(false, testSecret, nil)
	adapter.options.ProviderOptions.DevelopmentMode = false
	if err := adapter.ValidateConnection(context.Background(), testConnection()); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("error = %v", err)
	}
}

const testSecret = `{"api_key":"iris-test-key","base_url":"https://iris.test/iris/api/v1"}`

func testAdapter(live bool, secret string, provider roundTripFunc) *Adapter {
	return NewAdapter(nil, Options{
		ProviderOptions: connectors.ProviderOptions{DevelopmentMode: true, HTTPClient: &http.Client{Transport: provider, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}},
		Live:            live,
		Connection: func(_ context.Context, ref automation.ConnectionRef) (*connectors.Connection, error) {
			return &connectors.Connection{ID: ref.ConnectionID, CompanyID: ref.CompanyID, Provider: ref.Provider, SecretRef: secret}, nil
		},
		Beneficiary: func(_ context.Context, _ automation.ConnectionRef, ref string) (Beneficiary, error) {
			bank, account, _ := strings.Cut(ref, ":")
			return Beneficiary{Bank: bank, Account: account}, nil
		},
	})
}

func testConnection() automation.ConnectionRef {
	return automation.ConnectionRef{CompanyID: 7, ConnectionID: 11, Provider: Provider}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixtureResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req, ContentLength: int64(len(body))}
}

func testInstruction(amount, currency string) payments.Instruction {
	return payments.Instruction{
		Reference:         automation.ExternalReference{Connection: testConnection(), ObjectType: "treasury_payment_item", ObjectID: "item-42"},
		Correlation:       automation.Correlation{ID: "corr-42"},
		BeneficiaryRef:    "bca:1234",
		BeneficiaryName:   "Budi",
		Amount:            automation.ExactAmount{Amount: accountingmoney.Must(amount, 2), Currency: currency},
		EndToEndReference: "e2e-42",
	}
}
