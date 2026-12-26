// Package bankfeeds defines provider-neutral bank-feed contracts.
package bankfeeds

import (
	"context"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
)

// Transaction is normalized before it reaches the banking statement service. Reference is a number that the provider
// gives to one transaction only. A provider without such numbers sets Mark, which has to be the same whenever it sends the
// transaction again and of no other one, and Number, if there is anything for people to read.
type Transaction struct {
	Reference             automation.ExternalReference
	Mark, Number          string
	Account               automation.ExternalReference
	Amount                automation.ExactAmount
	BookedAt              time.Time
	ValueDate             time.Time
	Description           string
	CounterpartyReference string
	ProviderStatus        string
}

// SyncRequest asks for the transactions after a cursor, which is empty at first. None is older than From.
type SyncRequest struct {
	Connection automation.ConnectionRef
	Account    automation.ExternalReference
	Cursor     string
	From       time.Time
	To         time.Time
}

type TransactionPage struct {
	Transactions []Transaction
	NextCursor   string
	HasMore      bool
}

// InboundEvent is verified by the adapter before it enters the durable inbox
// in the bank-feed application service.
type InboundEvent struct {
	Reference   automation.ExternalReference
	OccurredAt  time.Time
	EventType   string
	PayloadHash string
}

// FeedPort is implemented by a provider adapter. Polling and callback paths
// must converge on the same normalized transaction ingestion service.
type FeedPort interface {
	ValidateConnection(context.Context, automation.ConnectionRef) error
	Transactions(context.Context, SyncRequest) (TransactionPage, error)
}

// WebhookVerifier is optional because not every bank provider supports webhooks.
type WebhookVerifier interface {
	VerifyWebhook(context.Context, automation.ConnectionRef, map[string]string, []byte) (InboundEvent, error)
}
