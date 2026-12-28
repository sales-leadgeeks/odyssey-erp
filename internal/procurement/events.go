package procurement

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// GRNLineEvent describes individual line values for integration mapping.
type GRNLineEvent struct {
	ProductID int64
	Qty       float64
	UnitCost  float64
	Value     *fx.Decimal // what the line costs; nil is Qty times UnitCost
}

// GRNPostedEvent captures details required to post a GRN to the ledger.
type GRNPostedEvent struct {
	ID          int64
	Number      string
	SupplierID  int64
	WarehouseID int64
	ReceivedAt  time.Time
	// PostedBy is the posting user; the journal and its audit row record it.
	PostedBy int64
	Lines    []GRNLineEvent
}

// APInvoicePostedEvent contains metadata for AP invoice postings.
type APInvoicePostedEvent struct {
	ID         int64
	Number     string
	SupplierID int64
	// The goods come from a receipt or from an order; both are zero otherwise.
	GRNID, POID int64
	Total       float64
	BaseAmount  float64 // the total in the base currency
	BaseTax     float64 // the input tax in it
	PostedAt    time.Time
	// PostedBy is the posting user; the journal and its audit row record it.
	PostedBy int64
}

// APPaymentPostedEvent describes AP payment details for integration.
type APPaymentPostedEvent struct {
	ID          int64
	Number      string
	APInvoiceID int64
	// BaseAmount is the money in the base currency.
	BaseAmount    float64
	CashAccountID int64           // where the money left, 0 for the bank account of the payment or that of all payments
	Withheld      []AccountAmount // for tax, in the base currency; the supplier is owed that less, too
	PaidAt        time.Time
	PostedBy      int64
}

// AccountAmount is an amount for an account.
type AccountAmount struct {
	AccountID int64
	Amount    float64
}

// APInvoiceVoidedEvent names a posted invoice that has been voided.
type APInvoiceVoidedEvent struct {
	ID       int64
	Number   string
	VoidedBy int64
}

// DebitNotePostedEvent describes a posted debit note for ledger integration.
type DebitNotePostedEvent struct {
	ID          int64
	Number      string
	SupplierID  int64
	APInvoiceID int64
	// GRNID and POID are those of the invoice, GoodsReturnID the return that
	// the note settles; each may be zero.
	GRNID, POID, GoodsReturnID int64
	// AccountID is the account that somebody has chosen for a note on an invoice from the opening balances.
	AccountID int64
	// BaseAmount is the total in the base currency.
	BaseAmount float64
	BaseTax    float64 // the part of it that is input tax
	PostedAt   time.Time
	PostedBy   int64
}

// IntegrationHandler posts procurement documents to the ledger, on the
// transaction that changes the document: neither exists without the other.
type IntegrationHandler interface {
	HandleGRNPosted(ctx context.Context, tx pgx.Tx, evt GRNPostedEvent) error
	HandleAPInvoicePosted(ctx context.Context, tx pgx.Tx, evt APInvoicePostedEvent) error
	HandleAPInvoiceVoided(ctx context.Context, tx pgx.Tx, evt APInvoiceVoidedEvent) error
	HandleAPPaymentPosted(ctx context.Context, tx pgx.Tx, evt APPaymentPostedEvent) error
	HandleDebitNotePosted(ctx context.Context, tx pgx.Tx, evt DebitNotePostedEvent) error
}
