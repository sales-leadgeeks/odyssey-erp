package shopify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// Adapter implements connectors.ProviderAdapter for Shopify.
type Adapter struct {
	logger  *slog.Logger
	options connectors.ProviderOptions
}

func NewAdapter(logger *slog.Logger, options ...connectors.ProviderOptions) *Adapter {
	var opts connectors.ProviderOptions
	if len(options) > 0 {
		opts = options[0]
	}
	return &Adapter{logger: logger, options: opts}
}

type Credentials struct {
	ShopURL       string `json:"shop_url"`
	AccessToken   string `json:"access_token"`
	AppSecret     string `json:"app_secret"`
	WebhookSecret string `json:"webhook_secret"`
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	secret, err := a.options.ResolveSecret(conn)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal([]byte(secret), &creds); err != nil {
		return Credentials{}, fmt.Errorf("shopify: invalid credential format: %w", err)
	}
	if strings.TrimSpace(creds.ShopURL) == "" || strings.TrimSpace(creds.AccessToken) == "" {
		return Credentials{}, errors.New("shopify: shop_url and access_token are required")
	}
	parsed, err := url.Parse(creds.ShopURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return Credentials{}, errors.New("shopify: shop_url must be an absolute URL")
	}
	if !a.options.DevelopmentMode && parsed.Scheme != "https" {
		return Credentials{}, errors.New("shopify: production shop_url must use HTTPS")
	}
	return creds, nil
}

func (a *Adapter) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	if _, err := a.credentials(conn); err != nil {
		return fmt.Errorf("shopify: validate credentials: %w", err)
	}
	return nil
}

func (a *Adapter) CheckHealth(ctx context.Context, conn *connectors.Connection) (connectors.ConnectionStatus, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	if a.options.DevelopmentMode {
		return connectors.StatusHealthy, nil
	}
	if err := newClient(creds.ShopURL, creds.AccessToken, a.options).get(ctx, "/shop.json", nil, nil); err != nil {
		return connectors.StatusActionRequired, err
	}
	return connectors.StatusHealthy, nil
}

func (a *Adapter) RefreshToken(ctx context.Context, conn *connectors.Connection) error {
	return connectors.ErrUnsupportedOperation
}

func (a *Adapter) VerifyCallbackSignature(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}
	secret := creds.WebhookSecret
	if secret == "" {
		secret = creds.AppSecret
	}
	if strings.TrimSpace(secret) == "" {
		return errors.New("shopify: webhook_secret or app_secret is required for callbacks")
	}
	signature := connectors.Header(headers, "X-Shopify-Hmac-Sha256")
	if signature == "" {
		return errors.New("shopify: missing X-Shopify-Hmac-Sha256 header")
	}
	if !verifyWebhookSignature(secret, signature, payload) {
		return errors.New("shopify: invalid webhook signature")
	}
	return nil
}

// ExecuteCommand implements connectors.ProviderAdapter. What a shop is told is worked out anew each time, in
// internal/marketplace, and not sent as a command.
func (a *Adapter) ExecuteCommand(_ context.Context, _ *connectors.Connection, cmd *connectors.OutboxCommand) error {
	if cmd == nil {
		return errors.New("shopify: command is required")
	}
	return connectors.Refused(http.StatusBadRequest, fmt.Errorf("shopify: %w: %s", connectors.ErrUnsupportedOperation, cmd.CommandType))
}

// refundTime is how long the shop may take to send an order while it waits for our answer, for which it has little patience.
const refundTime = 4 * time.Second

// TranslateWebhook implements connectors.ProviderAdapter. Every notice brings the whole order as it was then; that of money
// given back does not, so the order is fetched.
func (a *Adapter) TranslateWebhook(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	topic := connectors.Header(headers, "X-Shopify-Topic")
	if topic == "" {
		return nil, errors.New("shopify: missing X-Shopify-Topic header")
	}
	notice := connectors.Header(headers, "X-Shopify-Webhook-Id")
	if notice == "" {
		return nil, errors.New("shopify: missing X-Shopify-Webhook-Id header")
	}
	eventType, known := map[string]string{
		"orders/create":    "ecommerce.order.created",
		"orders/updated":   "ecommerce.order.updated",
		"orders/cancelled": "ecommerce.order.cancelled",
		"refunds/create":   "ecommerce.order.updated",
	}[topic]
	if !known {
		a.logger.Info("shopify: unhandled webhook topic", slog.String("topic", topic))
		return nil, nil
	}
	if topic == "refunds/create" {
		var refund struct {
			OrderID int64 `json:"order_id"`
		}
		if err := json.Unmarshal(payload, &refund); err != nil || refund.OrderID <= 0 {
			return nil, errors.New("shopify: refunds/create names no order")
		}
		ctx, cancel := context.WithTimeout(ctx, refundTime)
		defer cancel()
		var answer struct {
			Order json.RawMessage `json:"order"`
		}
		if err := a.about(ctx, conn, "/orders/", text(refund.OrderID), ".json", nil, &answer); errors.Is(err, connectors.ErrShopLacks) {
			return nil, nil // deleted since
		} else if err != nil { // which may repeat a secret, and would be in the log
			return nil, fmt.Errorf("%w: the shop did not send the order of a refund", connectors.ErrProviderFailed)
		}
		payload = answer.Order
	}
	order, err := a.ReadOrder(payload)
	if err != nil {
		return nil, fmt.Errorf("shopify: %s: %w", topic, err)
	}
	return []*connectors.CanonicalEvent{{
		CompanyID:     conn.CompanyID,
		ConnectionID:  conn.ID,
		EventType:     eventType,
		EventTime:     order.UpdatedAt,
		CorrelationID: "shopify_order_" + order.ID,
		CausationID:   notice,
		Payload:       payload,
	}}, nil
}
