package ap

import (
	"time"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// APInvoiceStatus enumerates AP invoice statuses.
type APInvoiceStatus string

const (
	APStatusDraft  APInvoiceStatus = "DRAFT"
	APStatusPosted APInvoiceStatus = "POSTED"
	APStatusPaid   APInvoiceStatus = "PAID"
	APStatusVoid   APInvoiceStatus = "VOID"
)

// APInvoice model.
type APInvoice struct {
	ID             int64
	Number         string
	SupplierID     int64
	CompanyID      *int64
	SupplierName   string
	OpeningID      int64     // of the opening balances that brought it, 0 for an invoice of these books
	IssuedAt       time.Time // the date on it
	GRNID          *int64
	POID           *int64
	Currency       string
	OriginalAmount accountingmoney.Money
	BaseCurrency   string
	BaseAmount     accountingmoney.Money
	FXRate         fx.Decimal
	FXRateDate     time.Time
	FXRateSource   string
	FXRateLockedAt time.Time
	// The float fields below are legacy UI compatibility fields. New
	// accounting calculations must use the exact valuation fields above.
	Subtotal               float64
	TaxAmount              float64
	Total                  float64
	Status                 APInvoiceStatus
	DuplicateStatus        string
	AttachmentHash         *string
	SupplierDocumentNumber *string
	DueAt                  time.Time
	PostedAt               *time.Time
	PostedBy               *int64
	VoidedAt               *time.Time
	VoidedBy               *int64
	VoidReason             *string
	CreatedBy              int64
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// APInvoiceLine represents a line item on an AP invoice.
type APInvoiceLine struct {
	ID          int64
	APInvoiceID int64
	GRNLineID   *int64
	POLineID    *int64
	FreightID   *int64 // the freight charge that it is for, instead of a product
	ProductID   int64
	Description string
	Quantity    float64
	UnitPrice   float64
	DiscountPct float64
	TaxPct      float64
	Subtotal    float64
	TaxAmount   float64
	Total       float64
	CreatedAt   time.Time
	Unit        string // that the line is written in
	Written     units.Written
}

// Billed are the quantity and the price that stand on the line.
func (l APInvoiceLine) Billed() units.Written { return l.Written.Or(l.Quantity, l.UnitPrice) }

// APInvoiceWithDetails includes invoice with lines and supplier info.
type APInvoiceWithDetails struct {
	APInvoice
	SupplierName string
	Lines        []APInvoiceLine
	Payments     []APPaymentSummary
	PaidAmount   float64
	Balance      float64
}

// APPayment model.
type APPayment struct {
	ID             int64
	Number         string
	APInvoiceID    *int64 // Optional direct link
	SupplierID     int64
	SupplierName   string
	Amount         float64
	Currency       string
	OriginalAmount accountingmoney.Money
	BaseCurrency   string
	BaseAmount     accountingmoney.Money
	FXRate         fx.Decimal
	FXRateDate     time.Time
	FXRateSource   string
	FXRateLockedAt time.Time
	PaidAt         time.Time
	Method         string
	Note           string
	CreatedBy      int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Reversible     bool   // neither reversed nor a reversal, and it settles something
	AdvanceID      int64  // the advance that it is or belongs to, or zero
	BankAccount    string // through which it went, if it names one; only with its details
}

// APPaymentSummary for display in invoice detail.
type APPaymentSummary struct {
	ID              int64
	Number          string
	Amount          float64
	AllocatedAmount float64
	Withheld        float64
	PaidAt          time.Time
	Method          string
	Note            string
}

// APPaymentAllocation tracks how payments are applied to invoices.
type APPaymentAllocation struct {
	ID          int64
	APPaymentID int64
	APInvoiceID int64
	Amount      float64
	CreatedAt   time.Time
}

// APPaymentAllocationDetail includes invoice context for a payment allocation.
type APPaymentAllocationDetail struct {
	ID             int64
	APPaymentID    int64
	APInvoiceID    int64
	InvoiceNumber  string
	POID           *int64
	InvoiceStatus  APInvoiceStatus
	InvoiceTotal   float64
	DueAt          time.Time
	Amount         float64 // with what was withheld
	Withheld       float64
	Currency       string
	OriginalAmount accountingmoney.Money
	BaseCurrency   string
	BaseAmount     accountingmoney.Money
	FXRate         fx.Decimal
	FXRateDate     time.Time
	FXRateSource   string
	FXRateLockedAt time.Time
}

// APPaymentWithDetails includes payment with allocation breakdown and ledger status.
type APPaymentWithDetails struct {
	APPayment
	Allocations    []APPaymentAllocationDetail
	TotalAllocated float64 // with what was withheld
	TotalWithheld  float64
	Unallocated    float64
	LedgerPosted   bool
}

// --- Input DTOs ---

// CreateAPInvoiceInput for creating AP invoices.
type CreateAPInvoiceInput struct {
	CompanyID              int64 // the company the caller works in
	SupplierID             int64
	GRNID                  *int64
	POID                   *int64
	Number                 string
	Currency               string
	SupplierDocumentNumber *string
	AttachmentHash         *string
	Subtotal               float64
	TaxAmount              float64
	Total                  float64
	DueDate                time.Time
	CreatedBy              int64
	Lines                  []CreateAPInvoiceLineInput
}

// CreateAPInvoiceLineInput for invoice line items.
type CreateAPInvoiceLineInput struct {
	GRNLineID   *int64
	POLineID    *int64
	FreightID   *int64
	ProductID   int64
	Description string
	Quantity    float64
	UnitPrice   float64
	DiscountPct float64
	TaxPct      float64
	Written     units.Written
	// Net is the part of the order that the line bills, where a further unit has to do with it; nil is the quantity times
	// the price.
	Net *fx.Decimal
}

// CreateAPInvoiceFromGRNInput creates invoice from goods receipt.
type CreateAPInvoiceFromGRNInput struct {
	CompanyID int64 // the company the caller works in
	GRNID     int64
	DueDate   time.Time
	CreatedBy int64
	Number    string
}

// CreateAPInvoiceFromPOInput creates invoice from purchase order.
type CreateAPInvoiceFromPOInput struct {
	CompanyID int64 // the company the caller works in
	POID      int64
	DueDate   time.Time
	CreatedBy int64
	Number    string
}

// PostAPInvoiceInput for posting an invoice.
type PostAPInvoiceInput struct {
	CompanyID int64 // the company the caller works in
	InvoiceID int64
	PostedBy  int64
	Automatic bool // by itself, which the policy has to allow
}

// VoidAPInvoiceInput for voiding an invoice.
type VoidAPInvoiceInput struct {
	CompanyID  int64 // the company the caller works in
	InvoiceID  int64
	VoidedBy   int64
	VoidReason string
}

// CreateAPPaymentInput for creating AP payments.
type CreateAPPaymentInput struct {
	CompanyID   int64 // the company the caller works in
	Number      string
	Currency    string
	SupplierID  int64
	Amount      float64
	PaidAt      time.Time
	Method      string
	Note        string
	CreatedBy   int64
	Allocations []PaymentAllocationInput

	BatchID       int64 // the payment batch that paid it: the money has left
	BankAccountID int64 // through which it went; zero for the ledger account of all payments
}

// PaymentAllocationInput for allocating payment to invoices.
type PaymentAllocationInput struct {
	APInvoiceID int64
	Amount      float64 // of money
	withheld    float64 // for tax, which settles the invoice as well
}

// ListAPInvoicesRequest for filtering invoices.
type ListAPInvoicesRequest struct {
	CompanyID  int64 // the company the caller works in
	Status     APInvoiceStatus
	SupplierID int64
	FromDate   time.Time
	ToDate     time.Time
	Limit      int
	Offset     int
}

// MatchingPolicy defines tolerance rules.
type MatchingPolicy struct {
	ID                  int64
	Name                string
	CompanyID           *int64
	SupplierID          *int64
	CategoryID          *int64
	QtyTolerancePct     float64
	PriceTolerancePct   float64
	TaxTolerancePct     float64
	FreightTolerancePct float64
	TotalToleranceAmt   float64
	RequireReceipt      bool // goods have to have arrived
	AutoPost            bool // what matches is posted without anybody looking at it
	EffectiveFrom       time.Time
	EffectiveTo         *time.Time
	SupplierName        string // in lists
}

// MatchingRun represents a match execution result.
type MatchingRun struct {
	ID                int64
	APInvoiceID       int64
	PolicyID          *int64
	Status            string // MATCHED, WITHIN_TOLERANCE, EXCEPTION, DUPLICATE_REVIEW
	InvoiceTotal      float64
	POTotal           *float64
	GRNTotal          *float64
	Reasons           []string
	ActionRecommended string
	RunBy             *int64
	RunAt             time.Time
	Lines             []MatchingRunLine
}

// MatchingRunLine represents line-level match result.
type MatchingRunLine struct {
	ID              int64
	MatchingRunID   int64
	APInvoiceLineID int64
	POLineID        *int64
	GRNLineID       *int64
	InvoiceQty      float64
	InvoicePrice    float64
	POQty           *float64
	POPrice         *float64
	GRNQty          *float64
	LinePriorQty    *float64 // billed before on this line of the order
	PriorQty        *float64 // billed before, for the same product of the order
	InvoiceTaxPct   float64
	POTaxPct        *float64
	Status          string // MATCHED, WITHIN_TOLERANCE, EXCEPTION
	Reasons         []string
}

// APException represents an exception requiring review.
type APException struct {
	ID              int64
	APInvoiceID     int64
	APMatchingRunID *int64
	ExceptionType   string // MISMATCH, MISSING_MAPPING, SUPPLIER_HOLD, CLOSED_PERIOD, OVERDUE_RECEIPT, DUPLICATE
	Severity        string // LOW, MEDIUM, HIGH, CRITICAL
	Status          string // OPEN, IN_REVIEW, RESOLVED, REJECTED
	OwnerID         *int64
	SLADueAt        *time.Time
	Reason          string
	Evidence        *string
	Comments        []string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResolvedAt      *time.Time
	ResolvedBy      *int64
}

// APExceptionResolutionEvent is immutable evidence for one terminal
// exception transition. Resolution comments live here rather than in the
// mutable workbench row so the original decision history cannot be rewritten.
type APExceptionResolutionEvent struct {
	ID            int64
	APExceptionID int64
	CompanyID     int64
	FromStatus    string
	ToStatus      string
	Comment       string
	ActorID       int64
	CreatedAt     time.Time
}
