package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// What a callback can be refused for. Anything else is a failure of our own, after which
// the provider should try again.
var (
	ErrConnectionNotFound  = errors.New("connectors: connection not found")
	ErrConnectionDisabled  = errors.New("connectors: connection is disabled")
	ErrInvalidSignature    = errors.New("connectors: invalid webhook signature")
	ErrUnreadableWebhook   = errors.New("connectors: webhook cannot be read")
	ErrRefundBeforePayment = errors.New("connectors: refund of a payment that has not arrived yet")
)

// InboxProcessor handles incoming provider webhooks and events safely.
type InboxProcessor struct {
	repo     InboxRepository
	registry *DefaultRegistry
	logger   *slog.Logger
}

// NewInboxProcessor creates a new processor for incoming webhooks.
func NewInboxProcessor(repo InboxRepository, registry *DefaultRegistry, logger *slog.Logger) *InboxProcessor {
	return &InboxProcessor{repo: repo, registry: registry, logger: logger}
}

// ProcessWebhook checks a callback, stores it as it came, and then does what it means. A
// callback that was stored but not finished is finished when the provider sends it again.
func (p *InboxProcessor) ProcessWebhook(ctx context.Context, connectionID int64, companyID int64, headers map[string]string, payload []byte) error {
	conn, err := p.repo.GetConnection(ctx, companyID, connectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConnectionNotFound
	}
	if err != nil {
		return fmt.Errorf("connectors: load connection: %w", err)
	}
	adapter, err := p.registry.GetAdapter(conn.Provider)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConnectionNotFound, err)
	}
	if err := adapter.VerifyCallbackSignature(ctx, &conn, headers, payload); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSignature, err)
	}
	// Only somebody who knows the secret learns that it is disabled.
	if conn.Status == StatusDisabled {
		return ErrConnectionDisabled
	}

	number := webhookEventID(conn.Provider, headers, payload)
	payload = Storable(payload)
	raw := payload
	if discreet, ok := adapter.(Discreet); ok {
		raw = discreet.WithoutPeople(payload)
	}
	if !json.Valid(raw) { // a sign-out at an identity provider is a form
		raw, _ = json.Marshal(strings.ToValidUTF8(string(payload), "\uFFFD"))
	}
	inbox, err := p.repo.InsertInboxEvent(ctx, InboxEventInput{
		CompanyID: companyID, ConnectionID: connectionID, ProviderEventID: number, RawPayload: raw,
	})
	if err != nil {
		return fmt.Errorf("connectors: store webhook: %w", err)
	}
	if inbox.Processed {
		p.logger.Info("webhook was processed before", slog.String("provider_event_id", inbox.ProviderEventID))
		return nil
	}
	events, err := adapter.TranslateWebhook(ctx, &conn, headers, payload)
	if errors.Is(err, ErrProviderFailed) {
		return fmt.Errorf("connectors: ask about the webhook: %w", err)
	}
	if err != nil {
		if notes, ok := p.repo.(RefusalNotes); ok { // what it was about is missing here, which somebody has to know
			if failed := notes.NoteRefusal(ctx, inbox, shared.CleanText(err.Error(), 500)); failed != nil {
				p.logger.Error("note a refused webhook", slog.Any("error", failed))
			}
		}
		return fmt.Errorf("%w: %w", ErrUnreadableWebhook, err)
	}
	if err := p.repo.ApplyWebhook(ctx, inbox, events); err != nil {
		return fmt.Errorf("connectors: apply webhook: %w", err)
	}
	p.logger.Info("webhook processed", slog.Int("events", len(events)), slog.String("provider_event_id", inbox.ProviderEventID))
	return nil
}

// RefusalNotes remembers why a callback could not be read.
type RefusalNotes interface {
	NoteRefusal(ctx context.Context, inbox InboxEvent, problem string) error
}

// unstorable is what JSON may contain and the database does not take: a NUL, or half of a character.
var unstorable = regexp.MustCompile(`\\u(0000|[dD][89abAB])`)

// Storable returns a payload without the characters that the database does not take. Anything else in it means the same.
func Storable(payload []byte) []byte {
	if !unstorable.Match(payload) {
		return payload
	}
	var value any
	exact := json.NewDecoder(bytes.NewReader(payload))
	exact.UseNumber() // numbers of a provider can be longer than what a float keeps
	if exact.Decode(&value) != nil || exact.More() {
		return payload // no JSON
	}
	clean, err := json.Marshal(withoutNUL(value))
	if err != nil {
		return payload
	}
	return clean
}

func withoutNUL(value any) any {
	switch value := value.(type) {
	case string:
		return strings.ReplaceAll(value, "\x00", "")
	case []any:
		for i := range value {
			value[i] = withoutNUL(value[i])
		}
	case map[string]any:
		for _, name := range slices.Collect(maps.Keys(value)) {
			one := value[name]
			delete(value, name)
			value[strings.ReplaceAll(name, "\x00", "")] = withoutNUL(one)
		}
	}
	return value
}

// CheckAddress answers a provider that asks whether an address is ours, and notes that it has asked.
func (p *InboxProcessor) CheckAddress(ctx context.Context, connectionID, companyID int64, query url.Values) (string, error) {
	conn, err := p.repo.GetConnection(ctx, companyID, connectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConnectionNotFound
	}
	if err != nil {
		return "", fmt.Errorf("connectors: load connection: %w", err)
	}
	adapter, err := p.registry.GetAdapter(conn.Provider)
	if err != nil {
		return "", ErrConnectionNotFound
	}
	checker, ok := adapter.(AddressChecker)
	if !ok {
		return "", ErrConnectionNotFound
	}
	answer, err := checker.CheckAddress(&conn, query)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSignature, err)
	}
	if notes, ok := p.repo.(AddressNotes); ok {
		if err := notes.AddressChecked(ctx, conn); err != nil {
			return "", fmt.Errorf("connectors: note that the address was checked: %w", err)
		}
	}
	return answer, nil
}

// webhookEventID returns a provider event identifier without generating a
// random value. Random fallbacks made identical webhook replays look like new
// events and defeated the inbox uniqueness constraint.
func webhookEventID(provider string, headers map[string]string, payload []byte) string {
	if value := Header(headers, "X-Provider-Event-Id", "X-Shopify-Webhook-Id", "X-DHL-Event-Id", "X-Message-Reference", "X-WhatsApp-Event-Id", "Stripe-Event-Id"); value != "" {
		return value
	}
	if provider == "stripe" {
		var event struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(payload, &event) == nil && strings.TrimSpace(event.ID) != "" {
			return event.ID
		}
	}
	return ProviderPayloadID(payload)
}
