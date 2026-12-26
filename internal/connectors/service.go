package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type ConnectionCreateInput struct {
	CompanyID   int64
	Provider    string
	Type        string
	Name        string
	SecretRef   string
	TokenExpiry *time.Time
}

type PaymentIntentInput struct {
	CompanyID         int64
	ConnectionID      int64
	SourceType        string
	SourceID          int64
	Amount            float64
	Currency          string
	Status            string
	ProviderReference string
	CheckoutURL       string
}

// PaymentIntent is the connector-owned view used for recovery and lifecycle
// updates. It deliberately does not expose SQLC types to callers.
type PaymentIntent struct {
	ID                int64
	CompanyID         int64
	ConnectionID      int64
	SourceType        string
	SourceID          int64
	Amount            float64
	Refunded          float64
	Currency          string
	Status            PaymentStatus
	ProviderReference string
	ProviderObjectID  string // what the provider calls it
	CheckoutURL       string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type PaymentIntentEventInput struct {
	CompanyID         int64
	ConnectionID      int64
	ProviderReference string
	EventType         string
	ProviderEventID   string
	OccurredAt        time.Time
	RawPayload        []byte
	Payment           PaymentFacts
}

// PaymentIntentRepository is optional so existing connector administration
// fakes remain small, while the PostgreSQL repository can provide atomic
// lifecycle updates and timeout recovery.
type PaymentIntentRepository interface {
	GetPaymentIntentByProviderReference(ctx context.Context, companyID, connectionID int64, providerReference string) (PaymentIntent, error)
	// PaymentsOf lists the payments that were started for a document, newest first.
	PaymentsOf(ctx context.Context, companyID int64, sourceType string, sourceID int64) ([]PaymentIntent, error)
	// SetCheckout stores where the customer pays. A payment that has already arrived keeps
	// its state.
	SetCheckout(ctx context.Context, companyID, intentID int64, objectID, checkoutURL string) error
	// CheckoutFailed notes that the provider gave no page to pay on.
	CheckoutFailed(ctx context.Context, companyID, intentID int64) error
	ApplyPaymentIntentEvent(ctx context.Context, input PaymentIntentEventInput) (PaymentTransitionResult, error)
}

// PaymentRefundRequest describes a durable refund command. Without an amount, such as
// "1250.50", everything that is left of the payment goes back.
type PaymentRefundRequest struct {
	CompanyID       int64
	PaymentIntentID int64
	ActorID         int64
	Amount          string
	Reason          string
	RefundKey       string
}

type PaymentRefundRequestResult struct {
	RefundID          int64
	OutboxCommandID   int64
	ProviderReference string
}

// PaymentRefundRepository persists a refund request and its provider command
// in one transaction, then advances the refund state as the command and
// provider callback progress.
type PaymentRefundRepository interface {
	RequestPaymentRefund(ctx context.Context, input PaymentRefundRequest) (PaymentRefundRequestResult, error)
	MarkPaymentRefundProcessing(ctx context.Context, companyID, connectionID int64, refundKey string) error
	MarkPaymentRefundFailed(ctx context.Context, companyID, connectionID int64, refundKey string, cause error) error
}

type OutboxEnqueueInput struct {
	CompanyID     int64
	ConnectionID  int64
	CommandType   string
	CorrelationID string
	Payload       []byte
}

type InboxEventInput struct {
	CompanyID       int64
	ConnectionID    int64
	ProviderEventID string
	RawPayload      []byte
}

type OutboxCommandStateUpdate struct {
	CompanyID   int64
	ID          int64
	State       string
	NextAttempt time.Time
	Problem     string // why the last attempt failed
	Unclear     bool   // whether the provider has done it nevertheless
	Answer      []byte // of the provider, in JSON
}

type InboxRepository interface {
	GetConnection(ctx context.Context, companyID, connectionID int64) (Connection, error)
	InsertInboxEvent(ctx context.Context, input InboxEventInput) (InboxEvent, error)
	// ApplyWebhook does what a stored callback means, all of it or nothing, and once.
	ApplyWebhook(ctx context.Context, inbox InboxEvent, events []*CanonicalEvent) error
}

type OutboxRepository interface {
	GetConnection(ctx context.Context, companyID, connectionID int64) (Connection, error)
	GetPendingOutboxCommands(ctx context.Context, limit int32) ([]OutboxCommand, error)
	// ClaimOutboxCommand atomically claims a due, non-exhausted command: it
	// bumps attempts and leases the row. It returns pgx.ErrNoRows when the
	// command is owned by another run, not yet due, or exhausted.
	ClaimOutboxCommand(ctx context.Context, companyID, id int64) (OutboxCommand, error)
	// DeadLetterExhaustedOutboxCommands closes commands during whose last attempt the program stopped, records them as
	// dead letters, and returns them.
	DeadLetterExhaustedOutboxCommands(ctx context.Context) ([]OutboxCommand, error)
	UpdateOutboxCommandState(ctx context.Context, update OutboxCommandStateUpdate) error
}

// ConnectorDeadLetterWriter records an exhausted connector command without
// changing the generic outbox repository contract used by administration
// fakes.
type ConnectorDeadLetterWriter interface {
	RecordConnectorDeadLetter(context.Context, OutboxCommand, error) error
}

// PaymentRefundStateRepository lets the connector outbox update the durable
// refund request as it is dispatched or dead-lettered.
type PaymentRefundStateRepository interface {
	MarkPaymentRefundProcessing(context.Context, int64, int64, string) error
	// MarkPaymentRefundFailed is for a refund that was not made for certain, or of which nobody knows. Only the amount of
	// the first can be refunded again.
	MarkPaymentRefundFailed(ctx context.Context, companyID, connectionID int64, refundKey string, cause error) error
}

// Repository is the persistence boundary for connector administration and
// outbound commands. SQLC types stay inside its PostgreSQL implementation.
type Repository interface {
	ListConnections(ctx context.Context, companyID int64) ([]Connection, error)
	CreateConnection(ctx context.Context, input ConnectionCreateInput) (Connection, error)
	GetConnection(ctx context.Context, companyID, connectionID int64) (Connection, error)
	UpdateConnectionStatus(ctx context.Context, companyID, connectionID int64, status ConnectionStatus, problem string) (Connection, error)
	CreatePaymentIntent(ctx context.Context, input PaymentIntentInput) (int64, error)
	EnqueueOutboxCommand(ctx context.Context, input OutboxEnqueueInput) (int64, error)
}

// Service provides administration and management methods for external connections.
type Service struct {
	repo      Repository
	vault     *shared.Vault
	registry  *DefaultRegistry
	returnURL string
}

// SetReturnURL is the page that customers see after they have paid.
func (s *Service) SetReturnURL(url string) { s.returnURL = url }

// NewService creates a new connectors management service.
func NewService(repo Repository, vault *shared.Vault, registry *DefaultRegistry) *Service {
	return &Service{
		repo:     repo,
		vault:    vault,
		registry: registry,
	}
}

// ListConnections returns all connections for the given company.
func (s *Service) ListConnections(ctx context.Context, companyID int64) ([]Connection, error) {
	return s.repo.ListConnections(ctx, companyID)
}

// ErrUnknownProvider is returned when a connection names a provider that has
// no adapter registered in the live registry (for example mockpay outside
// connector development mode).
var ErrUnknownProvider = errors.New("connectors: unknown provider")

// ErrProviderFailed is returned when a provider refuses what it was asked for, or does not
// answer.
var ErrProviderFailed = errors.New("connectors: the provider did not do it")

// ErrRefused marks an answer with which a provider has definitely not done what it was asked for.
var ErrRefused = errors.New("connectors: the provider refused")

type refusal struct{ error }

func (r refusal) Unwrap() []error { return []error{r.error, ErrRefused} }

// Refused marks the error of an answer in the 400s, except those that say to try later, or that it was asked for before
// (Midtrans answers 406 to a refund that it has made under the same key). After any other failure, such as no answer,
// nobody knows whether the provider has done it. The answer is about this attempt only: an earlier one may have worked.
func Refused(status int, err error) error {
	switch {
	case status < 400 || status > 499:
		return err
	case status == http.StatusNotAcceptable || status == http.StatusRequestTimeout || status == http.StatusConflict || status == http.StatusTooEarly || status == http.StatusTooManyRequests:
		return err
	}
	return refusal{err}
}

func init() {
	for err, message := range map[error]string{
		ErrProviderFailed:     "Penyedia menolak atau tidak menjawab; periksa koneksinya di Integrasi / The provider refused or did not answer; check the connection under Integrations",
		ErrConnectionNotFound: "Koneksi ini tidak ditemukan / This connection was not found",
		ErrConnectionDisabled: "Koneksi ini dinonaktifkan / This connection is disabled",
		ErrRefundTooLarge:     "Jumlah ini lebih besar dari sisa pembayarannya / This is more than what is left of the payment",
		errWholeRupiah:        "Penyedia hanya menerima rupiah bulat / The provider only takes whole rupiah",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// ProviderRegistered reports whether an adapter is registered under key.
func (s *Service) ProviderRegistered(key string) bool {
	if s == nil || s.registry == nil {
		return false
	}
	_, err := s.registry.GetAdapter(key)
	return err == nil
}

// CreateConnection creates a new connection, encrypting the secret before storage.
// The provider must have an adapter registered; otherwise ErrUnknownProvider
// is returned and nothing is stored.
func (s *Service) CreateConnection(ctx context.Context, params CreateConnectionParams) (Connection, error) {
	if !s.ProviderRegistered(params.Provider) {
		return Connection{}, fmt.Errorf("%w: %q", ErrUnknownProvider, params.Provider)
	}
	if s.vault == nil {
		return Connection{}, errors.New("connectors: credential vault is unavailable")
	}
	cipherText, err := s.vault.EncryptSecure(params.SecretPlaintext)
	if err != nil {
		return Connection{}, err
	}
	return s.repo.CreateConnection(ctx, ConnectionCreateInput{
		CompanyID:   params.CompanyID,
		Provider:    params.Provider,
		Type:        params.Type,
		Name:        params.Name,
		SecretRef:   cipherText,
		TokenExpiry: params.TokenExpiry,
	})
}

// healthTimeout is how long a provider may take to answer when a connection is enabled.
const healthTimeout = 20 * time.Second

// UpdateConnectionStatus disables a connection, or enables it with what its provider says
// about the credentials: healthy, or something to do with the reason in LastError.
func (s *Service) UpdateConnectionStatus(ctx context.Context, companyID int64, connectionID int64, status string) (Connection, error) {
	if ConnectionStatus(status) == StatusDisabled {
		return s.repo.UpdateConnectionStatus(ctx, companyID, connectionID, StatusDisabled, "")
	}
	conn, err := s.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return Connection{}, err
	}
	for {
		health, problem, err := s.probe(ctx, conn)
		if err != nil {
			return Connection{}, err
		}
		stored, err := s.repo.UpdateConnectionStatus(ctx, companyID, connectionID, health, problem)
		if err != nil || stored.SecretRef == "" || stored.SecretRef == conn.SecretRef || ctx.Err() != nil {
			return stored, err
		}
		conn = stored // somebody has replaced the secret meanwhile; that one is meant
	}
}

// probe asks the provider of a connection whether it works with the secret that it is given with, and says what is wrong.
func (s *Service) probe(ctx context.Context, conn Connection) (health ConnectionStatus, problem string, err error) {
	adapter, err := s.registry.GetAdapter(conn.Provider)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrUnknownProvider, err)
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	health = StatusActionRequired
	refusal := adapter.ValidateConnection(ctx, &conn)
	if refusal == nil {
		health, refusal = adapter.CheckHealth(ctx, &conn)
	}
	if refusal == nil {
		return health, "", nil
	}
	if health == "" || health == StatusHealthy {
		health = StatusActionRequired
	}
	return health, s.unnamed(&conn, refusal.Error()), nil
}

// unnamed takes the secrets of a connection out of a text of its provider, some of which repeat what they were sent. Such
// texts are shown to people, stored and sent as notices.
func (s *Service) unnamed(conn *Connection, text string) string {
	return withoutSecrets(s.vault, conn, text)
}

// connection returns a connection that may be used, and its adapter.
func (s *Service) connection(ctx context.Context, companyID, connectionID int64) (Connection, ProviderAdapter, error) {
	conn, err := s.repo.GetConnection(ctx, companyID, connectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, nil, ErrConnectionNotFound
	}
	if err != nil {
		return Connection{}, nil, err
	}
	if conn.Status == StatusDisabled {
		return Connection{}, nil, ErrConnectionDisabled
	}
	adapter, err := s.registry.GetAdapter(conn.Provider)
	return conn, adapter, err
}

// enabled returns the first connection of a company to a provider that is not disabled.
func (s *Service) enabled(ctx context.Context, companyID int64, provider string) (int64, error) {
	connections, err := s.repo.ListConnections(ctx, companyID)
	if err != nil {
		return 0, fmt.Errorf("list connections: %w", err)
	}
	disabled := false
	for _, c := range connections {
		if c.Provider != provider {
			continue
		}
		if c.Status != StatusDisabled {
			return c.ID, nil
		}
		disabled = true
	}
	if disabled {
		return 0, fmt.Errorf("%w: %q", ErrConnectionDisabled, provider)
	}
	return 0, fmt.Errorf("connectors: no connection found for provider %q", provider)
}

// CreateConnectionParams represents the input to create a new connection.
type CreateConnectionParams struct {
	CompanyID       int64
	Provider        string
	Type            string
	Name            string
	SecretPlaintext string
	TokenExpiry     *time.Time
}

type CreateCheckoutIntentRequest struct {
	CompanyID     int64
	ConnectionID  int64
	SourceType    string
	SourceID      int64
	Amount        float64
	Currency      string
	CustomerName  string
	CustomerEmail string
	Description   string
	OrderID       string
}

type CreateCheckoutIntentResult struct {
	PaymentIntentID int64
	Token           string
	RedirectURL     string
}

type RecoverCheckoutIntentResult struct {
	PaymentIntentID int64
	Status          PaymentStatus
	ProviderStatus  string
	Applied         bool
}

// CheckoutOrder is the payload of the command payment.create_checkout. Value is an amount
// such as "1250.50"; GrossAmount is the same in whole rupiah, for providers that want that.
type CheckoutOrder struct {
	OrderID       string `json:"order_id"`
	Value         string `json:"value"`
	GrossAmount   int64  `json:"gross_amount,omitempty"`
	Currency      string `json:"currency"`
	CustomerName  string `json:"customer_name"`
	CustomerEmail string `json:"customer_email"`
	Description   string `json:"description,omitempty"`
	ReturnURL     string `json:"return_url,omitempty"`
}

// checkoutLife is how long a link that a customer has is offered again rather than another
// one: no provider keeps it open for longer than a day.
const checkoutLife = 23 * time.Hour

// PageOpen reports whether the customer can still pay on the page of the provider. After a
// card was refused, another one can be tried on it.
func (p PaymentIntent) PageOpen() bool {
	return p.CheckoutURL != "" && (p.Status == PaymentStatusPending || p.Status == PaymentStatusFailed) && time.Since(p.CreatedAt) < checkoutLife
}

// CreateCheckoutIntent asks a provider for a page on which a customer pays, and remembers
// for what. While such a page is open for the same amount, it is returned again, so that
// nobody has two of them.
func (s *Service) CreateCheckoutIntent(ctx context.Context, req CreateCheckoutIntentRequest) (CreateCheckoutIntentResult, error) {
	if req.Amount <= 0 || math.IsNaN(req.Amount) || math.IsInf(req.Amount, 0) {
		return CreateCheckoutIntentResult{}, errors.New("connectors: checkout amount must be positive and finite")
	}
	req.OrderID, req.Currency = strings.TrimSpace(req.OrderID), strings.ToUpper(strings.TrimSpace(req.Currency))
	if req.OrderID == "" {
		return CreateCheckoutIntentResult{}, errors.New("connectors: checkout order ID is required")
	}
	if len(req.Currency) != 3 {
		return CreateCheckoutIntentResult{}, errors.New("connectors: checkout currency is required")
	}
	order := CheckoutOrder{OrderID: req.OrderID, Value: strconv.FormatFloat(req.Amount, 'f', 2, 64), Currency: req.Currency,
		CustomerName: req.CustomerName, CustomerEmail: req.CustomerEmail, Description: req.Description, ReturnURL: s.returnURL}
	if req.Currency == "IDR" {
		whole, err := idrMinorUnits(req.Amount)
		if err != nil {
			return CreateCheckoutIntentResult{}, err
		}
		order.GrossAmount = whole
	}
	conn, adapter, err := s.connection(ctx, req.CompanyID, req.ConnectionID)
	if err != nil {
		return CreateCheckoutIntentResult{}, err
	}
	if conn.Type != "payment" {
		return CreateCheckoutIntentResult{}, ErrConnectionNotFound
	}
	payments, _ := s.repo.(PaymentIntentRepository)
	if payments != nil {
		started, err := payments.PaymentsOf(ctx, req.CompanyID, req.SourceType, req.SourceID)
		if err != nil {
			return CreateCheckoutIntentResult{}, fmt.Errorf("connectors: look for open payments: %w", err)
		}
		for _, p := range started {
			if p.ConnectionID == conn.ID && p.PageOpen() && p.Currency == req.Currency && math.Abs(p.Amount-req.Amount) < 0.005 {
				return CreateCheckoutIntentResult{PaymentIntentID: p.ID, RedirectURL: p.CheckoutURL}, nil
			}
		}
	}

	// Persist the intent before calling the provider. If the provider accepts the
	// request and the HTTP response times out, recovery can look up the same
	// provider reference instead of creating a second checkout.
	intentID, err := s.repo.CreatePaymentIntent(ctx, PaymentIntentInput{
		CompanyID: req.CompanyID, ConnectionID: req.ConnectionID, SourceType: req.SourceType, SourceID: req.SourceID,
		Amount: req.Amount, Currency: req.Currency, Status: string(PaymentStatusCreated), ProviderReference: req.OrderID,
	})
	if err != nil {
		return CreateCheckoutIntentResult{}, fmt.Errorf("connectors: create payment intent: %w", err)
	}
	result := CreateCheckoutIntentResult{PaymentIntentID: intentID}
	payload, err := json.Marshal(order)
	if err != nil {
		return result, err
	}
	cmd := &OutboxCommand{CompanyID: req.CompanyID, ConnectionID: req.ConnectionID, CommandType: "payment.create_checkout", CorrelationID: req.OrderID, Payload: payload}
	if err := adapter.ExecuteCommand(ctx, &conn, cmd); err != nil {
		if payments != nil { // nobody has a link to it; news of it still count, should there be any
			if closeErr := payments.CheckoutFailed(ctx, req.CompanyID, intentID); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
		return result, fmt.Errorf("%w: %w", ErrProviderFailed, err)
	}
	var answer struct {
		Token       string `json:"token"`
		RedirectURL string `json:"redirect_url"`
		ObjectID    string `json:"object_id"`
	}
	if err := json.Unmarshal(cmd.Payload, &answer); err != nil {
		return result, err
	}
	result.Token, result.RedirectURL = answer.Token, answer.RedirectURL
	if payments != nil {
		if err := payments.SetCheckout(ctx, req.CompanyID, intentID, answer.ObjectID, answer.RedirectURL); err != nil {
			return result, fmt.Errorf("connectors: persist checkout intent: %w", err)
		}
	}
	return result, nil
}

// PaymentConnections lists what a company can take payments with.
func (s *Service) PaymentConnections(ctx context.Context, companyID int64) ([]Connection, error) {
	all, err := s.repo.ListConnections(ctx, companyID)
	return slices.DeleteFunc(all, func(c Connection) bool { return c.Type != "payment" || c.Status == StatusDisabled }), err
}

// PaymentsOf lists the payments that were started for a document, newest first.
func (s *Service) PaymentsOf(ctx context.Context, companyID int64, sourceType string, sourceID int64) ([]PaymentIntent, error) {
	payments, ok := s.repo.(PaymentIntentRepository)
	if !ok {
		return nil, nil
	}
	return payments.PaymentsOf(ctx, companyID, sourceType, sourceID)
}

// RecoverCheckoutIntent resolves an ambiguous provider call through a status
// lookup and applies the result through the same monotonic lifecycle reducer
// used by callbacks. No new checkout or refund request is sent.
func (s *Service) RecoverCheckoutIntent(ctx context.Context, companyID, connectionID int64, orderID string) (RecoverCheckoutIntentResult, error) {
	if strings.TrimSpace(orderID) == "" {
		return RecoverCheckoutIntentResult{}, errors.New("connectors: recovery order ID is required")
	}
	conn, adapter, err := s.connection(ctx, companyID, connectionID)
	if err != nil {
		return RecoverCheckoutIntentResult{}, err
	}
	lookup, ok := adapter.(PaymentStatusLookup)
	if !ok {
		return RecoverCheckoutIntentResult{}, fmt.Errorf("connectors: provider %q does not support payment status recovery", conn.Provider)
	}
	payments, ok := s.repo.(PaymentIntentRepository)
	if !ok {
		return RecoverCheckoutIntentResult{}, errors.New("connectors: payment persistence is not configured")
	}
	intent, err := payments.GetPaymentIntentByProviderReference(ctx, companyID, connectionID, orderID)
	if err != nil {
		return RecoverCheckoutIntentResult{}, err
	}
	snapshot, err := lookup.LookupPaymentStatus(ctx, &conn, PaymentReference{OrderID: orderID, ObjectID: intent.ProviderObjectID})
	if err != nil {
		return RecoverCheckoutIntentResult{}, err
	}
	var transition PaymentTransitionResult
	for _, event := range snapshot.events(companyID, connectionID, orderID) {
		applied, err := payments.ApplyPaymentIntentEvent(ctx, event)
		if err != nil {
			return RecoverCheckoutIntentResult{}, err
		}
		if applied.Applied || !transition.Applied {
			transition = applied
		}
	}
	result := RecoverCheckoutIntentResult{PaymentIntentID: intent.ID, ProviderStatus: snapshot.Status, Applied: transition.Applied, Status: transition.ToStatus}
	if !result.Applied {
		result.Status = intent.Status
	}
	return result, nil
}

// RequestPaymentRefund records a PENDING refund before placing its provider
// command in the durable connector outbox. Retries reuse RefundKey and cannot
// create a second refund request for the same payment intent.
func (s *Service) RequestPaymentRefund(ctx context.Context, input PaymentRefundRequest) (PaymentRefundRequestResult, error) {
	if input.CompanyID <= 0 || input.PaymentIntentID <= 0 {
		return PaymentRefundRequestResult{}, errors.New("connectors: refund company and payment intent are required")
	}
	if input.Amount != "" {
		if amount, err := shared.ParseAmount(input.Amount); err != nil || amount <= 0 {
			return PaymentRefundRequestResult{}, errors.New("connectors: refund amount must be positive")
		}
	}
	if strings.TrimSpace(input.RefundKey) == "" {
		return PaymentRefundRequestResult{}, errors.New("connectors: refund key is required")
	}
	repo, ok := s.repo.(PaymentRefundRepository)
	if !ok {
		return PaymentRefundRequestResult{}, errors.New("connectors: refund persistence is not configured")
	}
	return repo.RequestPaymentRefund(ctx, input)
}

var errWholeRupiah = errors.New("connectors: IDR checkout amount must be a positive whole rupiah amount")

func idrMinorUnits(amount float64) (int64, error) {
	rounded := math.Round(amount)
	if rounded <= 0 || math.Abs(amount-rounded) > 1e-9 || rounded > math.MaxInt64 {
		return 0, errWholeRupiah
	}
	return int64(rounded), nil
}

// ErrNoMessaging is returned when no company of a user can send messages in a channel.
var ErrNoMessaging = fmt.Errorf("connectors: no company of the recipient sends messages this way: %w", notifications.ErrNoWay)

// EnqueueMessage implements notifications.MessagingEnqueuer: it sends an SMS or a WhatsApp
// message to somebody who works here, through the connection of a company they work in.
func (s *Service) EnqueueMessage(ctx context.Context, msg notifications.OutboundMessage) error {
	repo, ok := s.repo.(interface {
		ConnectionForUser(ctx context.Context, userID int64, provider string) (companyID, connectionID int64, err error)
	})
	if !ok {
		return ErrNoMessaging
	}
	companyID, connectionID, err := repo.ConnectionForUser(ctx, msg.RecipientID, msg.Channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoMessaging
	}
	if err != nil {
		return fmt.Errorf("connectors: look for a messaging connection: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"to": msg.To, "content": msg.Content})
	if err != nil {
		return err
	}
	_, err = s.repo.EnqueueOutboxCommand(ctx, OutboxEnqueueInput{CompanyID: companyID, ConnectionID: connectionID, CommandType: "messaging.send", CorrelationID: msg.CorrelationID, Payload: payload})
	return err
}

// EnqueueBIExport asynchronously enqueues a BI export payload to an object storage provider (e.g. AWS S3).
func (s *Service) EnqueueBIExport(ctx context.Context, companyID int64, provider string, objectKey string, content string, mimeType string, correlationID string) error {
	connID, err := s.enabled(ctx, companyID, provider)
	if err != nil {
		return err
	}

	payload := map[string]string{
		"object_key": objectKey,
		"content":    content,
		"mime_type":  mimeType,
	}
	payloadBytes, _ := json.Marshal(payload)

	_, err = s.repo.EnqueueOutboxCommand(ctx, OutboxEnqueueInput{
		CompanyID:     companyID,
		ConnectionID:  connID,
		CommandType:   "bi.export",
		CorrelationID: correlationID,
		Payload:       payloadBytes,
	})
	return err
}
