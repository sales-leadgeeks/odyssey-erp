package mockpay

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// Adapter implements the connectors.ProviderAdapter interface for a mock payment gateway.
type Adapter struct {
	logger *slog.Logger
}

// NewAdapter creates a new mock payment gateway adapter.
func NewAdapter(logger *slog.Logger) *Adapter {
	return &Adapter{logger: logger}
}

// ValidateConnection simulates connection validation.
func (a *Adapter) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	a.logger.Info("validating mockpay connection", slog.String("name", conn.Name))
	if conn.SecretRef == "" {
		return fmt.Errorf("mockpay: secret reference is required")
	}
	return nil
}

// CheckHealth simulates a health check, always returning healthy.
func (a *Adapter) CheckHealth(ctx context.Context, conn *connectors.Connection) (connectors.ConnectionStatus, error) {
	a.logger.Info("checking health for mockpay", slog.String("name", conn.Name))
	return connectors.StatusHealthy, nil
}

// RefreshToken is a no-op since mockpay doesn't use OAuth.
func (a *Adapter) RefreshToken(ctx context.Context, conn *connectors.Connection) error {
	return nil
}

// VerifyCallbackSignature simulates signature validation.
func (a *Adapter) VerifyCallbackSignature(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	if connectors.Header(headers, "X-Provider-Signature") == "" {
		return fmt.Errorf("mockpay: missing signature")
	}
	return nil
}

// PaymentChargePayload defines the canonical schema for a charge command.
type PaymentChargePayload struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
	Source   string  `json:"source"`
}

// ExecuteCommand routes outbound commands to the correct mock simulation.
func (a *Adapter) ExecuteCommand(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand) error {
	a.logger.Info("mockpay executing command",
		slog.String("command", cmd.CommandType),
		slog.String("correlation_id", cmd.CorrelationID),
	)

	switch cmd.CommandType {
	case "payment.create_checkout":
		var order connectors.CheckoutOrder
		if err := json.Unmarshal(cmd.Payload, &order); err != nil {
			return fmt.Errorf("mockpay: failed to parse checkout payload: %w", err)
		}
		var err error
		cmd.Payload, err = json.Marshal(map[string]string{"token": order.OrderID, "object_id": "mock-" + order.OrderID, "redirect_url": order.ReturnURL + "?order=" + order.OrderID})
		return err
	case "payment.refund":
		return nil
	case "payment.charge":
		var payload PaymentChargePayload
		if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
			return fmt.Errorf("mockpay: failed to parse charge payload: %w", err)
		}

		a.logger.Info("mockpay processing charge",
			slog.Float64("amount", payload.Amount),
			slog.String("currency", payload.Currency),
		)

		// Simulating successful network execution
		return nil

	default:
		return fmt.Errorf("mockpay: unsupported command type: %s", cmd.CommandType)
	}
}

// Notice is what a test sends as if the gateway had: a payment, or a refund of one.
type Notice struct {
	OrderID  string `json:"order_id"`
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
	RefundID string `json:"refund_id"`
}

// TranslateWebhook parses a notice.
func (a *Adapter) TranslateWebhook(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	var notice Notice
	if err := json.Unmarshal(payload, &notice); err != nil {
		return nil, fmt.Errorf("mockpay: %w", err)
	}
	if notice.OrderID == "" {
		return nil, fmt.Errorf("mockpay: order_id is required")
	}
	event := &connectors.CanonicalEvent{
		CompanyID:     conn.CompanyID,
		ConnectionID:  conn.ID,
		EventType:     "payment.captured",
		EventTime:     time.Now(),
		CorrelationID: notice.OrderID,
		CausationID:   connectors.Header(headers, "X-Provider-Event-Id"),
		Payload:       payload,
		Payment:       connectors.PaymentFacts{Amount: notice.Amount, Currency: notice.Currency, RefundID: notice.RefundID},
	}
	if notice.RefundID != "" {
		event.EventType = "payment.partially_refunded"
	}
	return []*connectors.CanonicalEvent{event}, nil
}
