package midtrans

import (
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Adapter implements the connectors.ProviderAdapter interface for Midtrans.
type Adapter struct {
	logger  *slog.Logger
	options connectors.ProviderOptions
}

// NewAdapter keeps the original vault argument for compatibility while
// allowing the application to pass shared provider transport options. The
// options form is used by production wiring and contract tests.
func NewAdapter(logger *slog.Logger, vault *shared.Vault, options ...connectors.ProviderOptions) *Adapter {
	var opts connectors.ProviderOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.Vault == nil {
		opts.Vault = vault
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Adapter{logger: logger, options: opts}
}

// Credentials is the encrypted connection payload for Midtrans. Production
// must opt into the live endpoints explicitly with is_prod=true; the default
// is the sandbox so a newly created connection cannot send live transactions
// accidentally.
type Credentials struct {
	ServerKey string `json:"server_key"`
	IsProd    bool   `json:"is_prod,omitempty"`
	BaseURL   string `json:"base_url,omitempty"`
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	secret, err := a.options.ResolveSecret(conn)
	if err != nil {
		return Credentials{}, err
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return Credentials{}, errors.New("midtrans: server_key is required")
	}

	var creds Credentials
	if err := json.Unmarshal([]byte(secret), &creds); err != nil {
		// Raw server keys are retained for backwards-compatible vaulted
		// connections. New production connections should use the structured
		// payload so is_prod can be explicit.
		if strings.HasPrefix(secret, "{") {
			return Credentials{}, fmt.Errorf("midtrans: invalid credential format: %w", err)
		}
		creds.ServerKey = secret
	}
	if strings.TrimSpace(creds.ServerKey) == "" {
		return Credentials{}, errors.New("midtrans: server_key is required")
	}
	if creds.BaseURL != "" {
		parsed, parseErr := url.Parse(creds.BaseURL)
		if parseErr != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return Credentials{}, errors.New("midtrans: base_url must be an absolute HTTP(S) URL")
		}
		if !a.options.DevelopmentMode && parsed.Scheme != "https" {
			return Credentials{}, errors.New("midtrans: production base_url must use HTTPS")
		}
	}
	return creds, nil
}

func (a *Adapter) client(creds Credentials) *Client {
	options := a.options
	if strings.TrimSpace(creds.BaseURL) != "" {
		options.BaseURL = creds.BaseURL
	}
	return NewClientWithOptions(creds.ServerKey, creds.IsProd, options)
}

func (a *Adapter) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	if _, err := a.credentials(conn); err != nil {
		return fmt.Errorf("midtrans: validate credentials: %w", err)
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

	orderID := "odyssey-health-check"
	if conn != nil && conn.ID > 0 {
		orderID = fmt.Sprintf("odyssey-health-check-%d", conn.ID)
	}
	statusCode, body, err := a.client(creds).ProbeTransactionStatus(ctx, orderID)
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	if statusCode == 404 || (statusCode >= 200 && statusCode < 300) {
		return connectors.StatusHealthy, nil
	}
	return connectors.StatusActionRequired, apiError(statusCode, body)
}

func (a *Adapter) RefreshToken(ctx context.Context, conn *connectors.Connection) error {
	// Midtrans server keys do not use an OAuth refresh flow.
	return nil
}

func (a *Adapter) VerifyCallbackSignature(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	var notif WebhookNotification
	if err := json.Unmarshal(payload, &notif); err != nil {
		return fmt.Errorf("midtrans: invalid webhook payload: %w", err)
	}
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}
	if !notif.VerifySignature(creds.ServerKey) {
		return errors.New("midtrans: signature validation failed")
	}
	return nil
}

func (a *Adapter) ExecuteCommand(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand) error {
	if cmd == nil {
		return errors.New("midtrans: command is required")
	}
	if conn == nil {
		return errors.New("midtrans: connection is required")
	}
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}

	switch cmd.CommandType {
	case "payment.create_checkout":
		return a.createCheckout(ctx, conn, cmd, creds)
	case "payment.refund":
		return a.refundPayment(ctx, conn, cmd, creds)
	case "payment.lookup":
		return a.lookupPayment(ctx, conn, cmd, creds)
	default:
		return fmt.Errorf("midtrans: unsupported command type: %s", cmd.CommandType)
	}
}

func (a *Adapter) createCheckout(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand, creds Credentials) error {
	a.logger.Info("executing Midtrans checkout command", slog.Int64("company_id", conn.CompanyID))

	var reqPayload CreateCheckoutPayload
	if err := json.Unmarshal(cmd.Payload, &reqPayload); err != nil {
		return fmt.Errorf("midtrans: invalid checkout payload: %w", err)
	}
	if strings.TrimSpace(reqPayload.OrderID) == "" || reqPayload.GrossAmount <= 0 {
		return errors.New("midtrans: order_id and positive gross_amount are required")
	}
	if reqPayload.Currency != "" && !strings.EqualFold(reqPayload.Currency, "IDR") {
		return fmt.Errorf("midtrans: unsupported checkout currency %q", reqPayload.Currency)
	}

	snapResp, err := a.client(creds).CreateSnapToken(ctx, SnapTokenRequest{
		TransactionDetails: TransactionDetails{
			OrderID:  reqPayload.OrderID,
			GrossAmt: reqPayload.GrossAmount,
		},
		CustomerDetails: CustomerDetails{
			FirstName: reqPayload.CustomerName,
			Email:     reqPayload.CustomerEmail,
		},
	})
	if err != nil {
		return err
	}

	result, err := json.Marshal(CheckoutResult{Token: snapResp.Token, RedirectURL: snapResp.RedirectURL})
	if err != nil {
		return fmt.Errorf("midtrans: encode checkout result: %w", err)
	}
	// The connector worker persists the command state, while the service
	// caller uses this response payload to persist the local payment intent.
	cmd.Payload = result
	return nil
}

func (a *Adapter) refundPayment(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand, creds Credentials) error {
	var reqPayload RefundPayload
	if err := json.Unmarshal(cmd.Payload, &reqPayload); err != nil {
		return fmt.Errorf("midtrans: invalid refund payload: %w", err)
	}
	if strings.TrimSpace(reqPayload.OrderID) == "" || strings.TrimSpace(reqPayload.RefundKey) == "" {
		return errors.New("midtrans: order_id and refund_key are required")
	}
	if cmd.Uncertain { // it may have been made; asking again under the same key is refused then
		status, err := a.client(creds).GetTransactionStatus(ctx, reqPayload.OrderID)
		if err != nil {
			return fmt.Errorf("midtrans: look for the refund: %w", errors.New(err.Error()))
		}
		for _, made := range status.refunds() {
			if made.RefundID == reqPayload.RefundKey {
				cmd.Payload, err = json.Marshal(RefundResult{OrderID: status.OrderID, TransactionID: status.TransactionID, TransactionStatus: status.TransactionStatus, RefundKey: reqPayload.RefundKey, RefundAmount: made.Amount})
				return err
			}
		}
	}
	response, err := a.client(creds).RefundTransaction(ctx, RefundRequest(reqPayload))
	if err != nil {
		return err
	}
	result, err := json.Marshal(RefundResult{
		OrderID:           response.OrderID,
		TransactionID:     response.TransactionID,
		TransactionStatus: response.TransactionStatus,
		RefundKey:         response.RefundKey,
		RefundAmount:      response.RefundAmount,
	})
	if err != nil {
		return fmt.Errorf("midtrans: encode refund result: %w", err)
	}
	cmd.Payload = result
	return nil
}

func (a *Adapter) lookupPayment(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand, creds Credentials) error {
	var reqPayload LookupPayload
	if err := json.Unmarshal(cmd.Payload, &reqPayload); err != nil {
		return fmt.Errorf("midtrans: invalid lookup payload: %w", err)
	}
	if strings.TrimSpace(reqPayload.OrderID) == "" {
		return errors.New("midtrans: order_id is required for lookup")
	}
	status, err := a.client(creds).GetTransactionStatus(ctx, reqPayload.OrderID)
	if err != nil {
		return err
	}
	result, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("midtrans: encode lookup result: %w", err)
	}
	cmd.Payload = result
	return nil
}

func (a *Adapter) TranslateWebhook(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	if conn == nil {
		return nil, errors.New("midtrans: connection is required")
	}
	var sent WebhookNotification
	if err := json.Unmarshal(payload, &sent); err != nil {
		return nil, fmt.Errorf("midtrans: invalid webhook payload: %w", err)
	}
	if strings.TrimSpace(sent.OrderID) == "" || strings.TrimSpace(sent.TransactionStatus) == "" {
		return nil, errors.New("midtrans: webhook order_id and transaction_status are required")
	}
	// The signature covers the order, the code and the amount, and not the state or the refunds. So a notice only
	// says that there is news; what it is, Midtrans is asked for.
	creds, err := a.credentials(conn)
	if err != nil {
		return nil, err
	}
	notif, err := a.client(creds).GetTransactionStatus(ctx, sent.OrderID)
	if errors.Is(err, connectors.ErrPaymentUnknown) {
		a.logger.Info("Midtrans sent a notice about an order that it does not know", slog.Int64("connection_id", conn.ID))
		return nil, nil // the test button of its dashboard
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", connectors.ErrProviderFailed, err)
	}
	if notif.OrderID != sent.OrderID {
		return nil, fmt.Errorf("%w: midtrans answered about another order", connectors.ErrProviderFailed)
	}

	causationID := connectors.Header(headers, "X-Midtrans-Event-Id", "X-Provider-Event-Id")
	if causationID == "" {
		causationID = notif.TransactionID
	}
	if causationID == "" {
		causationID = connectors.ProviderPayloadID(payload)
	}
	event := connectors.CanonicalEvent{
		CompanyID:     conn.CompanyID,
		ConnectionID:  conn.ID,
		EventType:     notif.eventType(),
		EventTime:     notif.happened(),
		CorrelationID: notif.OrderID,
		CausationID:   causationID,
		Payload:       payload,
		Payment:       notif.payment(),
	}
	if !notif.refunded() {
		return []*connectors.CanonicalEvent{&event}, nil
	}
	var events []*connectors.CanonicalEvent
	for _, refund := range notif.refunds() {
		one := event
		one.Payment = refund
		if !refund.At.IsZero() {
			one.EventTime = refund.At
		}
		events = append(events, &one)
	}
	return events, nil
}

func (n *WebhookNotification) refunded() bool {
	switch strings.ToLower(strings.TrimSpace(n.TransactionStatus)) {
	case "refund", "partial_refund", "chargeback", "partial_chargeback":
		return true
	}
	return false
}

// paidAt is when the money of a payment came, or zero: transaction_time is when the customer
// asked for a bank account to pay to, which may be days before.
func (n *WebhookNotification) paidAt() time.Time {
	for _, text := range []string{n.SettlementTime, n.TransactionTime} {
		if at, err := parseTransactionTime(text); err == nil {
			return at
		}
	}
	return time.Time{}
}

// happened is the time of what a notice says. Midtrans does not give one for a cancellation,
// an expiry or a refusal, so that is now.
func (n *WebhookNotification) happened() time.Time {
	switch strings.ToLower(strings.TrimSpace(n.TransactionStatus)) {
	case "capture", "settlement":
		if at := n.paidAt(); !at.IsZero() {
			return at
		}
	case "authorize", "pending":
		if at, err := parseTransactionTime(n.TransactionTime); err == nil {
			return at
		}
	}
	return time.Now()
}

func (n *WebhookNotification) payment() connectors.PaymentFacts {
	return connectors.PaymentFacts{Amount: n.GrossAmount, Currency: n.currency(), ObjectID: n.TransactionID}
}

func (n *WebhookNotification) currency() string {
	if n.Currency == "" {
		return "IDR" // the only one that Midtrans settles in
	}
	return n.Currency
}

// refunds returns each refund that a notice lists, or the single one that it is about.
func (n *WebhookNotification) refunds() []connectors.PaymentFacts {
	listed := n.Refunds
	if len(listed) == 0 {
		listed = []Refund{{RefundKey: n.RefundKey, RefundAmount: n.RefundAmount}}
	}
	refunds := make([]connectors.PaymentFacts, len(listed))
	for i, refund := range listed {
		id := refund.RefundKey
		if id == "" && refund.ID != 0 {
			id = strconv.FormatInt(refund.ID, 10)
		}
		if id == "" { // a bank that takes money back names nothing
			id = strings.ToLower(strings.TrimSpace(n.TransactionStatus)) + "-" + n.TransactionID
		}
		refunds[i] = connectors.PaymentFacts{Amount: refund.RefundAmount, Currency: n.currency(), ObjectID: n.TransactionID, RefundID: id, Reason: refund.Reason, Captured: n.GrossAmount, CapturedAt: n.paidAt()}
		if at, err := parseTransactionTime(refund.CreatedAt); err == nil {
			refunds[i].At = at
		}
	}
	return refunds
}

// eventType names the event for the other modules. Money counts only when the fraud check
// has accepted it: https://docs.midtrans.com/docs/https-notification-webhooks
func (n *WebhookNotification) eventType() string {
	fraud := strings.ToLower(strings.TrimSpace(n.FraudStatus))
	switch strings.ToLower(strings.TrimSpace(n.TransactionStatus)) {
	case "capture", "settlement":
		if fraud == "challenge" {
			return "payment.pending"
		}
		if fraud == "deny" {
			return "payment.failed"
		}
		if strings.EqualFold(strings.TrimSpace(n.TransactionStatus), "capture") {
			return "payment.captured"
		}
		return "payment.settled"
	case "authorize":
		return "payment.authorized"
	case "pending":
		return "payment.pending"
	case "expire":
		return "payment.expired"
	case "cancel":
		return "payment.cancelled"
	case "deny", "failure":
		return "payment.failed"
	case "partial_refund", "partial_chargeback":
		return "payment.partially_refunded"
	case "refund", "chargeback":
		return "payment.refunded"
	default:
		return "payment.unknown"
	}
}

type CreateCheckoutPayload struct {
	OrderID       string `json:"order_id"`
	GrossAmount   int64  `json:"gross_amount"`
	Currency      string `json:"currency,omitempty"`
	CustomerName  string `json:"customer_name"`
	CustomerEmail string `json:"customer_email"`
}

type CheckoutResult struct {
	Token       string `json:"token"`
	RedirectURL string `json:"redirect_url"`
}

type RefundPayload struct {
	OrderID   string `json:"order_id"`
	RefundKey string `json:"refund_key"`
	Amount    int64  `json:"amount,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type RefundResult struct {
	OrderID           string `json:"order_id"`
	TransactionID     string `json:"transaction_id,omitempty"`
	TransactionStatus string `json:"transaction_status"`
	RefundKey         string `json:"refund_key,omitempty"`
	RefundAmount      string `json:"refund_amount,omitempty"`
}

type LookupPayload struct {
	OrderID string `json:"order_id"`
}

// WebhookNotification represents the JSON payload sent by Midtrans webhooks.
type WebhookNotification struct {
	TransactionID     string   `json:"transaction_id"`
	OrderID           string   `json:"order_id"`
	GrossAmount       string   `json:"gross_amount"`
	PaymentType       string   `json:"payment_type"`
	TransactionTime   string   `json:"transaction_time"`
	TransactionStatus string   `json:"transaction_status"`
	FraudStatus       string   `json:"fraud_status"`
	StatusCode        string   `json:"status_code"`
	SignatureKey      string   `json:"signature_key"`
	Currency          string   `json:"currency"`
	RefundKey         string   `json:"refund_key"`
	RefundAmount      string   `json:"refund_amount"`
	Refunds           []Refund `json:"refunds"`
	SettlementTime    string   `json:"settlement_time"`
}

// Refund is one of the refunds in a notice.
type Refund struct {
	ID           int64  `json:"refund_chargeback_id"`
	RefundKey    string `json:"refund_key"`
	RefundAmount string `json:"refund_amount"`
	Reason       string `json:"reason"`
	CreatedAt    string `json:"created_at"`
}

// LookupPaymentStatus resolves an ambiguous checkout or refund request by
// querying Midtrans before any retry can create another financial operation.
func (a *Adapter) LookupPaymentStatus(ctx context.Context, conn *connectors.Connection, payment connectors.PaymentReference) (connectors.PaymentStatusSnapshot, error) {
	if conn == nil {
		return connectors.PaymentStatusSnapshot{}, errors.New("midtrans: connection is required")
	}
	creds, err := a.credentials(conn)
	if err != nil {
		return connectors.PaymentStatusSnapshot{}, err
	}
	status, err := a.client(creds).GetTransactionStatus(ctx, payment.OrderID)
	if err != nil {
		return connectors.PaymentStatusSnapshot{}, err
	}
	snapshot := connectors.PaymentStatusSnapshot{
		ProviderReference: status.OrderID,
		TransactionID:     status.TransactionID,
		Status:            status.TransactionStatus,
		EventType:         status.eventType(),
		OccurredAt:        status.happened(),
		Payment:           status.payment(),
	}
	if status.refunded() {
		snapshot.Refunds = status.refunds()
	}
	return snapshot, nil
}

// VerifySignature validates the webhook authenticity according to Midtrans
// documentation: SHA-512(order_id + status_code + gross_amount + ServerKey).
func (n *WebhookNotification) VerifySignature(serverKey string) bool {
	if n == nil || strings.TrimSpace(serverKey) == "" || n.OrderID == "" || n.StatusCode == "" || n.GrossAmount == "" || n.SignatureKey == "" {
		return false
	}
	payload := n.OrderID + n.StatusCode + n.GrossAmount + serverKey
	hash := sha512.Sum512([]byte(payload))
	expectedSig := hex.EncodeToString(hash[:])
	providedSig := strings.ToLower(strings.TrimSpace(n.SignatureKey))
	return subtle.ConstantTimeCompare([]byte(providedSig), []byte(expectedSig)) == 1
}

func parseTransactionTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, errors.New("transaction time is empty")
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed.UTC(), nil
	}
	wib := time.FixedZone("WIB", 7*60*60)
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", raw, wib)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

// Compile-time assertion that *Adapter satisfies ProviderAdapter.
var _ connectors.ProviderAdapter = (*Adapter)(nil)
