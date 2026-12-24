package procurement

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// GRNLineEvent describes individual line values for integration mapping.
type GRNLineEvent struct {
	ProductID int64
	Qty       float64
	UnitCost  float64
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
	GRNID      int64
	Total      float64
	BaseAmount float64
	PostedAt   time.Time
	// PostedBy is the posting user; the journal and its audit row record it.
	PostedBy int64
}

// APPaymentPostedEvent describes AP payment details for integration.
type APPaymentPostedEvent struct {
	ID          int64
	Number      string
	APInvoiceID int64
	Amount      float64
	PaidAt      time.Time
}

// GoodsReturnConfirmedEvent describes a confirmed goods return for inventory and debit note creation.
type GoodsReturnConfirmedEvent struct {
	ID          int64
	Number      string
	SupplierID  int64
	GRNID       int64
	WarehouseID int64
	ReturnDate  time.Time
	Lines       []GoodsReturnLineEvent
}

// GoodsReturnLineEvent describes individual return line values for integration.
type GoodsReturnLineEvent struct {
	GoodsReturnGRNLineID int64
	GRNLineID            int64
	ProductID            int64
	QuantityReturned     float64
	UnitCost             float64
}

// DebitNotePostedEvent describes a posted debit note for ledger integration.
type DebitNotePostedEvent struct {
	ID          int64
	Number      string
	SupplierID  int64
	APInvoiceID int64
	GRNID       int64
	Total       float64
	Subtotal    float64
	TaxAmount   float64
	PostedAt    time.Time
}

// IntegrationHandler receives procurement domain events for ledger integration.
type IntegrationHandler interface {
	// HandleGRNPosted posts on the transaction of the receipt.
	HandleGRNPosted(ctx context.Context, tx pgx.Tx, evt GRNPostedEvent) error
	HandleAPInvoicePosted(ctx context.Context, evt APInvoicePostedEvent) error
	HandleAPPaymentPosted(ctx context.Context, evt APPaymentPostedEvent) error
	HandleGoodsReturnConfirmed(ctx context.Context, evt GoodsReturnConfirmedEvent) error
	HandleDebitNotePosted(ctx context.Context, evt DebitNotePostedEvent) error
}
