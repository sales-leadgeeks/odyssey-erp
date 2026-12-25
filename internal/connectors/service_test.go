package connectors_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestCreateCheckoutIntentPersistsBeforeProviderCallAndUsesIDRUnits(t *testing.T) {
	repo := &checkoutRepo{connection: connectors.Connection{ID: 7, CompanyID: 42, Provider: "cert", Type: "payment", Status: connectors.StatusHealthy}}
	adapter := &checkoutAdapter{}
	registry := connectors.NewRegistry()
	registry.Register("cert", adapter)
	service := connectors.NewService(repo, nil, registry)

	result, err := service.CreateCheckoutIntent(context.Background(), connectors.CreateCheckoutIntentRequest{
		CompanyID:     42,
		ConnectionID:  7,
		SourceType:    "ar_invoice",
		SourceID:      99,
		Amount:        1_500_000,
		Currency:      "IDR",
		CustomerName:  "Sandbox Buyer",
		CustomerEmail: "buyer@example.com",
		OrderID:       "inv-99-cert",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.PaymentIntentID != 101 || result.Token == "" || repo.input.Status != string(connectors.PaymentStatusCreated) {
		t.Fatalf("result=%#v input=%#v", result, repo.input)
	}
	if repo.updatedURL == "" {
		t.Fatal("the page was not stored")
	}
	if adapter.grossAmount != 1_500_000 {
		t.Fatalf("provider gross amount=%d, want 1500000 IDR units", adapter.grossAmount)
	}
}

func TestCreateCheckoutIntentLeavesCreatedIntentForTimeoutRecovery(t *testing.T) {
	repo := &checkoutRepo{connection: connectors.Connection{ID: 7, CompanyID: 42, Provider: "cert", Type: "payment", Status: connectors.StatusHealthy}}
	adapter := &checkoutAdapter{err: errors.New("provider response timed out")}
	registry := connectors.NewRegistry()
	registry.Register("cert", adapter)
	service := connectors.NewService(repo, nil, registry)

	result, err := service.CreateCheckoutIntent(context.Background(), connectors.CreateCheckoutIntentRequest{
		CompanyID: 42, ConnectionID: 7, SourceType: "ar_invoice", SourceID: 99,
		Amount: 75000, Currency: "IDR", OrderID: "inv-99-timeout",
	})
	if err == nil || result.PaymentIntentID != 101 {
		t.Fatalf("timeout result=%#v err=%v", result, err)
	}
	if repo.input.Status != string(connectors.PaymentStatusCreated) || repo.updatedURL != "" {
		t.Fatalf("timeout intent was not left recoverable: input=%#v page=%q", repo.input, repo.updatedURL)
	}
}

type checkoutRepo struct {
	connection connectors.Connection
	input      connectors.PaymentIntentInput
	updatedURL string
	started    []connectors.PaymentIntent
	failed     int // pages that could not be made
}

func (r *checkoutRepo) ListConnections(context.Context, int64) ([]connectors.Connection, error) {
	return []connectors.Connection{r.connection}, nil
}
func (r *checkoutRepo) CreateConnection(context.Context, connectors.ConnectionCreateInput) (connectors.Connection, error) {
	return r.connection, nil
}
func (r *checkoutRepo) GetConnection(context.Context, int64, int64) (connectors.Connection, error) {
	return r.connection, nil
}
func (r *checkoutRepo) UpdateConnectionStatus(_ context.Context, _, _ int64, status connectors.ConnectionStatus, problem string) (connectors.Connection, error) {
	r.connection.Status, r.connection.LastError = status, &problem
	return r.connection, nil
}
func (r *checkoutRepo) CreatePaymentIntent(_ context.Context, input connectors.PaymentIntentInput) (int64, error) {
	r.input = input
	return 101, nil
}
func (r *checkoutRepo) EnqueueOutboxCommand(context.Context, connectors.OutboxEnqueueInput) (int64, error) {
	return 1, nil
}
func (r *checkoutRepo) SetCheckout(_ context.Context, _, _ int64, _, url string) error {
	r.updatedURL = url
	r.started = append(r.started, connectors.PaymentIntent{ID: 101, ConnectionID: r.input.ConnectionID, Status: connectors.PaymentStatusPending, CheckoutURL: url, Currency: r.input.Currency, Amount: r.input.Amount, CreatedAt: time.Now()})
	return nil
}
func (r *checkoutRepo) CheckoutFailed(context.Context, int64, int64) error {
	r.failed++
	return nil
}
func (r *checkoutRepo) PaymentsOf(context.Context, int64, string, int64) ([]connectors.PaymentIntent, error) {
	return r.started, nil
}
func (r *checkoutRepo) GetPaymentIntentByProviderReference(context.Context, int64, int64, string) (connectors.PaymentIntent, error) {
	return connectors.PaymentIntent{}, nil
}
func (r *checkoutRepo) ApplyPaymentIntentEvent(context.Context, connectors.PaymentIntentEventInput) (connectors.PaymentTransitionResult, error) {
	return connectors.PaymentTransitionResult{}, nil
}

type checkoutAdapter struct {
	err         error
	health      error
	grossAmount int64
}

func (a *checkoutAdapter) ValidateConnection(context.Context, *connectors.Connection) error {
	return nil
}
func (a *checkoutAdapter) CheckHealth(context.Context, *connectors.Connection) (connectors.ConnectionStatus, error) {
	return connectors.StatusHealthy, a.health
}
func (a *checkoutAdapter) RefreshToken(context.Context, *connectors.Connection) error { return nil }
func (a *checkoutAdapter) VerifyCallbackSignature(context.Context, *connectors.Connection, map[string]string, []byte) error {
	return nil
}
func (a *checkoutAdapter) ExecuteCommand(_ context.Context, _ *connectors.Connection, cmd *connectors.OutboxCommand) error {
	if a.err != nil {
		return a.err
	}
	var payload struct {
		GrossAmount int64 `json:"gross_amount"`
	}
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return err
	}
	a.grossAmount = payload.GrossAmount
	cmd.Payload = []byte(`{"token":"token-cert","redirect_url":"https://sandbox.invalid/cert"}`)
	return nil
}
func (a *checkoutAdapter) TranslateWebhook(context.Context, *connectors.Connection, map[string]string, []byte) ([]*connectors.CanonicalEvent, error) {
	return nil, nil
}

var _ connectors.Repository = (*checkoutRepo)(nil)
var _ connectors.ProviderAdapter = (*checkoutAdapter)(nil)

type countingCreateRepo struct {
	checkoutRepo
	creates int
	input   connectors.ConnectionCreateInput
}

func (r *countingCreateRepo) CreateConnection(_ context.Context, input connectors.ConnectionCreateInput) (connectors.Connection, error) {
	r.creates++
	r.input = input
	return connectors.Connection{ID: 1, CompanyID: input.CompanyID, Provider: input.Provider}, nil
}

func TestCreateConnectionRejectsUnregisteredProvider(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", "test-master-key")
	vault, err := shared.NewVault()
	if err != nil {
		t.Fatal(err)
	}
	registry := connectors.NewRegistry()
	registry.Register("stripe", &checkoutAdapter{})

	for _, tc := range []struct {
		name     string
		registry *connectors.DefaultRegistry
		provider string
	}{
		{name: "not registered", registry: registry, provider: "mockpay"},
		{name: "empty provider", registry: registry, provider: ""},
		{name: "case differs from registry key", registry: registry, provider: "Stripe"},
		{name: "nil registry", registry: nil, provider: "stripe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &countingCreateRepo{}
			service := connectors.NewService(repo, vault, tc.registry)
			_, err := service.CreateConnection(context.Background(), connectors.CreateConnectionParams{
				CompanyID: 42, Provider: tc.provider, Type: "payment", Name: "x", SecretPlaintext: "sk_test_secret",
			})
			if !errors.Is(err, connectors.ErrUnknownProvider) {
				t.Fatalf("err=%v, want ErrUnknownProvider", err)
			}
			if repo.creates != 0 {
				t.Fatalf("repository called %d times for an unknown provider", repo.creates)
			}
		})
	}
}

func TestCreateConnectionRejectsCatalogDisabledProvider(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", "test-master-key")
	vault, err := shared.NewVault()
	if err != nil {
		t.Fatal(err)
	}
	registry := connectors.NewRegistry()
	registry.Register("oidc", &checkoutAdapter{}) // adapter registry stays untouched; the catalog blocks creation
	repo := &countingCreateRepo{}
	service := connectors.NewService(repo, vault, registry)
	for _, provider := range []string{"oidc", "OIDC", " oidc "} {
		_, err := service.CreateConnection(context.Background(), connectors.CreateConnectionParams{
			CompanyID: 42, Provider: provider, Type: "identity", Name: "SSO", SecretPlaintext: "s",
		})
		if !errors.Is(err, connectors.ErrProviderDisabled) {
			t.Fatalf("%q: err=%v, want ErrProviderDisabled", provider, err)
		}
	}
	if repo.creates != 0 {
		t.Fatalf("repository called %d times", repo.creates)
	}
}

func TestCreateConnectionEncryptsTheSecret(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", "test-master-key")
	vault, err := shared.NewVault()
	if err != nil {
		t.Fatal(err)
	}
	registry := connectors.NewRegistry()
	registry.Register("stripe", &checkoutAdapter{})
	repo := &countingCreateRepo{}
	service := connectors.NewService(repo, vault, registry)
	if !service.ProviderRegistered("stripe") || service.ProviderRegistered("mockpay") {
		t.Fatal("ProviderRegistered does not reflect the registry")
	}

	secret := strings.Repeat("s", 4096) // several keys and a certificate
	if _, err := service.CreateConnection(context.Background(), connectors.CreateConnectionParams{
		CompanyID: 42, Provider: "stripe", Type: "payment", Name: "Stripe live", SecretPlaintext: secret,
	}); err != nil {
		t.Fatal(err)
	}
	if repo.creates != 1 || repo.input.CompanyID != 42 || repo.input.Provider != "stripe" {
		t.Fatalf("repo input=%#v creates=%d", repo.input, repo.creates)
	}
	if repo.input.SecretRef == secret || strings.Contains(repo.input.SecretRef, secret) {
		t.Fatal("secret stored in plaintext")
	}
}

// TestOneOpenPageForTheSameAmount: a second click gives the first link again.
func TestOneOpenPageForTheSameAmount(t *testing.T) {
	repo := &checkoutRepo{connection: connectors.Connection{ID: 7, CompanyID: 42, Provider: "cert", Type: "payment", Status: connectors.StatusHealthy}}
	registry := connectors.NewRegistry()
	registry.Register("cert", &checkoutAdapter{})
	service := connectors.NewService(repo, nil, registry)
	start := func(amount float64, order string) string {
		t.Helper()
		if _, err := service.CreateCheckoutIntent(t.Context(), connectors.CreateCheckoutIntentRequest{CompanyID: 42, ConnectionID: 7, SourceType: "ar_invoice", SourceID: 9, Amount: amount, Currency: "idr", OrderID: order}); err != nil {
			t.Fatal(err)
		}
		return repo.input.ProviderReference
	}
	if first, again := start(5000, "a"), start(5000, "b"); first != "a" || again != "a" {
		t.Fatalf("orders %q and %q, want one", first, again)
	}
	if other := start(4000, "c"); other != "c" {
		t.Fatalf("another amount gave the page of %q", other)
	}
	repo.started[1].CreatedAt = time.Now().Add(-24 * time.Hour)
	if later := start(4000, "d"); later != "d" {
		t.Fatalf("a page of yesterday was offered again: %q", later)
	}
}

// TestADisabledConnectionDoesNothing: it was only shown as disabled.
func TestADisabledConnectionDoesNothing(t *testing.T) {
	repo := &checkoutRepo{connection: connectors.Connection{ID: 7, CompanyID: 42, Provider: "cert", Type: "payment", Status: connectors.StatusDisabled}}
	registry := connectors.NewRegistry()
	adapter := &checkoutAdapter{}
	registry.Register("cert", adapter)
	service := connectors.NewService(repo, nil, registry)
	_, err := service.CreateCheckoutIntent(t.Context(), connectors.CreateCheckoutIntentRequest{CompanyID: 42, ConnectionID: 7, SourceType: "ar_invoice", SourceID: 9, Amount: 1, Currency: "IDR", OrderID: "a"})
	if !errors.Is(err, connectors.ErrConnectionDisabled) || repo.input.ProviderReference != "" {
		t.Fatalf("err=%v intent=%+v", err, repo.input)
	}
	if ways, err := service.PaymentConnections(t.Context(), 42); err != nil || len(ways) != 0 {
		t.Fatalf("offered %v, %v", ways, err)
	}
	if err := service.EnqueueBIExport(t.Context(), 42, "cert", "k", "c", "m", "x"); !errors.Is(err, connectors.ErrConnectionDisabled) {
		t.Fatalf("export: %v", err)
	}

	// Enabling asks the provider, and says what is wrong.
	if conn, err := service.UpdateConnectionStatus(t.Context(), 42, 7, "healthy"); err != nil || conn.Status != connectors.StatusHealthy {
		t.Fatalf("enabled: %+v, %v", conn, err)
	}
	adapter.health = errors.New("invalid API key")
	conn, err := service.UpdateConnectionStatus(t.Context(), 42, 7, "healthy")
	if err != nil || conn.Status != connectors.StatusActionRequired || conn.LastError == nil || *conn.LastError != "invalid API key" {
		t.Fatalf("enabled with a wrong key: %+v, %v", conn, err)
	}
}
