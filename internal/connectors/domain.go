package connectors

import (
	"context"
	"errors"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ConnectionStatus represents the health and state of a provider connection.
type ConnectionStatus string

const (
	StatusHealthy        ConnectionStatus = "healthy"
	StatusDegraded       ConnectionStatus = "degraded"
	StatusActionRequired ConnectionStatus = "action_required"
	StatusDisabled       ConnectionStatus = "disabled"
)

// Connection represents a company-scoped integration with an external provider.
type Connection struct {
	ID          int64
	CompanyID   int64
	Provider    string // e.g., "stripe", "dhl", "shopify"
	Type        string // e.g., "payment", "shipping", "marketplace"
	Name        string // User-friendly name
	SecretRef   string // Reference to encrypted secret or vault key
	Status      ConnectionStatus
	LastSync    *time.Time
	LastError   *string
	TokenExpiry *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time

	CheckedAt    *time.Time // when its provider was asked last
	FailingSince *time.Time
}

// GetCredentials securely decrypts the SecretRef using the application Vault.
func (c *Connection) GetCredentials(vault *shared.Vault) (string, error) {
	if c.SecretRef == "" {
		return "", nil
	}
	if vault == nil {
		return "", errors.New("connectors: credential vault is required")
	}
	return vault.DecryptSecure(c.SecretRef)
}

// SetCredentials encrypts the plaintext API key/secret and stores it in SecretRef.
func (c *Connection) SetCredentials(vault *shared.Vault, plaintext string) error {
	cipher, err := vault.EncryptSecure(plaintext)
	if err != nil {
		return err
	}
	c.SecretRef = cipher
	return nil
}

// ProviderAdapter defines the common interface every external provider must implement.
type ProviderAdapter interface {
	// ValidateConnection tests credentials and basic connectivity.
	ValidateConnection(ctx context.Context, conn *Connection) error

	// CheckHealth returns the current status of the provider.
	CheckHealth(ctx context.Context, conn *Connection) (ConnectionStatus, error)

	// RefreshToken attempts to refresh OAuth tokens if applicable.
	RefreshToken(ctx context.Context, conn *Connection) error

	// VerifyCallbackSignature ensures an incoming webhook is authentic.
	VerifyCallbackSignature(ctx context.Context, conn *Connection, headers map[string]string, payload []byte) error

	// ExecuteCommand handles an outbound command for this provider. It leaves the answer of the provider, in JSON, in the
	// payload.
	ExecuteCommand(ctx context.Context, conn *Connection, cmd *OutboxCommand) error

	// TranslateWebhook parses a raw provider webhook into zero or more canonical events.
	TranslateWebhook(ctx context.Context, conn *Connection, headers map[string]string, payload []byte) ([]*CanonicalEvent, error)
}

// FileStore is an adapter that keeps files.
type FileStore interface {
	// PutFile puts a file in the place of one of the same name, so that it can be tried again.
	PutFile(ctx context.Context, conn *Connection, name, contentType string, content []byte) error
}

// CanonicalEvent represents a provider-neutral event produced for domain modules.
type CanonicalEvent struct {
	ID            int64
	CompanyID     int64
	ConnectionID  int64
	EventType     string // e.g., "payment.captured", "shipment.delivered"
	EventTime     time.Time
	CorrelationID string
	CausationID   string
	Payload       []byte // JSON encoded canonical schema
	CreatedAt     time.Time
	Payment       PaymentFacts // of events named payment.*
}

// PaymentFacts is what a provider says about a payment, in amounts such as "1250.50" and
// not in its smallest unit. Nothing is guessed: what is empty was not said.
type PaymentFacts struct {
	Amount   string // captured, or refunded with this event
	Currency string
	ObjectID string // what the provider calls the payment or the checkout
	RefundID string
	Reason   string // of a refund
	Captured string // the whole payment, with news of a refund

	// At is when the refund was made, CapturedAt when the payment that it is about was.
	At, CapturedAt time.Time

	PageClosed  bool // the customer cannot use the page of the provider any more
	DisputeOver bool // this is how a dispute ended
	DisputeID   string
}

// OutboxCommand represents a domain module's request for a provider action.
type OutboxCommand struct {
	ID            int64
	CompanyID     int64
	ConnectionID  int64
	CommandType   string // e.g., "payment.create", "shipment.book"
	CorrelationID string
	Payload       []byte // JSON encoded canonical schema
	State         string // "pending", "processing", "completed", "failed", "dead_letter"
	Attempts      int
	Uncertain     bool // an attempt has ended without a clear answer: the provider may have done it
	NextAttempt   time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// InboxEvent represents a raw, deduplicated provider callback or polling result.
type InboxEvent struct {
	ID              int64
	CompanyID       int64
	ConnectionID    int64
	ProviderEventID string // Used for deduplication
	RawPayload      []byte
	Processed       bool
	CreatedAt       time.Time
	ProcessedAt     *time.Time
}

// ObjectMapping links a local Odyssey entity (e.g., product, order) to a remote provider entity.
type ObjectMapping struct {
	ID               int64
	CompanyID        int64
	ConnectionID     int64
	LocalEntityType  string
	LocalEntityID    int64
	RemoteEntityType string
	RemoteEntityID   string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// SyncRun tracks the execution and cursor state of an incremental synchronization.
type SyncRun struct {
	ID           int64
	CompanyID    int64
	ConnectionID int64
	SyncType     string
	Status       string
	CursorValue  *string
	StartedAt    time.Time
	CompletedAt  *time.Time
	ErrorMessage *string
}
