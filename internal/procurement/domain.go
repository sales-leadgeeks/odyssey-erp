package procurement

import (
	"errors"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Purchase request lifecycle statuses.
type PRStatus string

const (
	PRStatusDraft     PRStatus = "DRAFT"
	PRStatusSubmitted PRStatus = "SUBMITTED"
	PRStatusClosed    PRStatus = "CLOSED"
)

// Purchase order lifecycle statuses.
type POStatus string

const (
	POStatusDraft     POStatus = "DRAFT"
	POStatusApproval  POStatus = "APPROVAL"
	POStatusApproved  POStatus = "APPROVED"
	POStatusClosed    POStatus = "CLOSED"
	POStatusCancelled POStatus = "CANCELLED"
)

// Goods receipt statuses.
type GRNStatus string

const (
	GRNStatusDraft     GRNStatus = "DRAFT"
	GRNStatusPosted    GRNStatus = "POSTED"
	GRNStatusCancelled GRNStatus = "CANCELLED"
)

// AP invoice statuses.
type APInvoiceStatus string

const (
	APStatusDraft  APInvoiceStatus = "DRAFT"
	APStatusPosted APInvoiceStatus = "POSTED"
	APStatusPaid   APInvoiceStatus = "PAID"
	APStatusVoid   APInvoiceStatus = "VOID"
)

// PurchaseRequest domain model.
type PurchaseRequest struct {
	ID         int64
	CompanyID  int64
	Number     string
	SupplierID int64
	RequestBy  int64
	Status     PRStatus
	Note       string
}

// PRLine represents requested item.
type PRLine struct {
	ID        int64
	PRID      int64
	ProductID int64
	Qty       float64
	Note      string
	Written   units.Written
}

// PurchaseOrder domain model.
type PurchaseOrder struct {
	ID                  int64
	CompanyID           int64
	Number              string
	SupplierID          int64
	ExpectedWarehouseID int64
	Status              POStatus
	Currency            string
	ExpectedDate        time.Time
	Note                string
	Service             bool // nothing arrives
}

// POLine represents PO lines.
type POLine struct {
	ID        int64
	POID      int64
	ProductID int64
	Qty       float64
	Price     float64
	TaxID     int64
	Note      string
	Written   units.Written
}

// GoodsReceipt domain model.
type GoodsReceipt struct {
	ID          int64
	CompanyID   int64
	Number      string
	POID        int64
	SupplierID  int64
	WarehouseID int64
	Status      GRNStatus
	ReceivedAt  time.Time
	Note        string
}

// GRNDocument is a goods receipt as a page shows it. Amounts are text, exactly
// as stored.
type GRNDocument struct {
	GRN                           GoodsReceipt
	Supplier, Warehouse, PONumber string
	Currency, Rate                string // of the order; the rate only when it was converted
	Lines                         []GRNDocumentLine
}

// GRNDocumentLine is one line of a GRNDocument.
type GRNDocumentLine struct{ Product, Quantity, Unit, UnitCost string }

// GRNLine describes received goods.
type GRNLine struct {
	ID            int64
	GRNID         int64
	ProductID     int64
	Qty           float64
	UnitCost      float64
	LotNumber     string
	ExpiryDate    *time.Time
	SerialNumbers []string
	Written       units.Written
	// Value is what the line costs as a part of its order, exactly. nil is Qty times UnitCost.
	Value *fx.Decimal
	Typed bool // somebody has entered another cost than that of the order
}

// APInvoice model.
type APInvoice struct {
	ID         int64
	Number     string
	SupplierID int64
	GRNID      int64
	Currency   string
	Total      float64
	Status     APInvoiceStatus
	DueAt      time.Time
}

// APPayment model.
type APPayment struct {
	ID          int64
	Number      string
	APInvoiceID int64
	Amount      float64
}

// POListItem is a DTO for listing purchase orders with joined data.
type POListItem struct {
	ID           int64
	Number       string
	SupplierID   int64
	SupplierName string
	Status       POStatus
	Currency     string
	ExpectedDate time.Time
	CreatedAt    time.Time
	Total        float64
}

// GRNListItem is a DTO for listing goods receipts with joined data.
type GRNListItem struct {
	ID            int64
	Number        string
	POID          int64
	PONumber      string
	SupplierID    int64
	SupplierName  string
	WarehouseID   int64
	WarehouseName string
	Status        GRNStatus
	ReceivedAt    time.Time
	CreatedAt     time.Time
}

// ListFilters contains filter parameters for list queries.
type ListFilters struct {
	// CompanyID scopes workbench reads to the active tenant. A zero value is
	// retained for trusted internal callers that do not expose an HTTP view;
	// handlers must always populate it from the authenticated session.
	CompanyID  int64
	Status     string
	SupplierID int64
	Search     string
	SortBy     string
	SortDir    string // "asc" or "desc"
}

// GoodsReturnGRNStatus enumerates goods return statuses.
type GoodsReturnGRNStatus string

const (
	GoodsReturnStatusDraft     GoodsReturnGRNStatus = "DRAFT"
	GoodsReturnStatusConfirmed GoodsReturnGRNStatus = "CONFIRMED"
	GoodsReturnStatusCancelled GoodsReturnGRNStatus = "CANCELLED"
)

// GoodsReturnGRN domain model for supplier returns from a posted GRN.
type GoodsReturnGRN struct {
	ID          int64
	Number      string
	CompanyID   int64
	SupplierID  int64
	GRNID       int64
	WarehouseID int64
	ReturnDate  time.Time
	Status      GoodsReturnGRNStatus
	Reason      string
	Notes       *string
	CreatedBy   int64
	ConfirmedBy *int64
	ConfirmedAt *time.Time
	VoidedBy    *int64
	VoidedAt    *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Lines       []GoodsReturnGRNLine

	SupplierName  string
	WarehouseName string
	GRNNumber     string
	CreatedByName string
}

// GoodsReturnGRNLine represents a returned item line.
type GoodsReturnGRNLine struct {
	ID               int64
	GoodsReturnGRNID int64
	GRNLineID        int64
	ProductID        int64
	QuantityReturned float64
	UnitCost         float64
	Notes            *string
	LineOrder        int
	CreatedAt        time.Time
	UpdatedAt        time.Time

	ProductCode    string
	ProductName    string
	OriginalGRNQty float64
	LotNumber      string  // with which the goods arrived
	ReceiptCost    float64 // at which they arrived, in the currency of the company
	Written        units.Written
	Value          *fx.Decimal // as that of a GRNLine
}

// CreateGoodsReturnGRNInput for creating a goods return from a GRN.
type CreateGoodsReturnGRNInput struct {
	GRNID       int64
	CompanyID   int64
	SupplierID  int64
	WarehouseID int64
	ReturnDate  time.Time
	Reason      string
	Notes       *string
	CreatedBy   int64
	Lines       []GoodsReturnGRNLineInput
}

// GoodsReturnGRNLineInput for a return line.
type GoodsReturnGRNLineInput struct {
	GRNLineID        int64
	ProductID        int64
	QuantityReturned float64
	UnitCost         float64
	Notes            *string
	LineOrder        int
	Written          units.Written
}

var (
	// ErrInvalidState occurs when action violates status workflow.
	ErrInvalidState = errors.New("procurement: invalid state transition")
	// ErrNotFound indicates record missing.
	ErrNotFound = errors.New("procurement: not found")
	// ErrValidation indicates invalid input.
	ErrValidation = errors.New("procurement: invalid input")
	// ErrReturnsTooMuch refuses to send back more of a receipt than is left of it.
	ErrReturnsTooMuch = errors.New("procurement: more goods returned than received")
	// ErrNothingReturned refuses a return without goods or without a reason.
	ErrNothingReturned = errors.New("procurement: return without goods")
	// ErrReturnDate refuses a day on which the goods cannot have left.
	ErrReturnDate = errors.New("procurement: day of a return")
	// ErrReturnReason refuses a return that does not say why.
	ErrReturnReason = errors.New("procurement: return without a reason")
	// ErrGoodsReturnNotFound indicates a goods return record was not found.
	ErrGoodsReturnNotFound = errors.New("procurement: goods return not found")
	// ErrGoodsReturnAlreadyConfirmed indicates the return is already confirmed.
	ErrGoodsReturnAlreadyConfirmed = errors.New("procurement: goods return already confirmed")
	// ErrCompanyScopeRequired indicates a request did not carry an authenticated
	// tenant identity. Background callers may continue to use the legacy
	// context-free contract, but browser requests must be tenant-scoped.
	ErrCompanyScopeRequired = errors.New("procurement: company scope is required")
	// ErrCompanyScopeMismatch indicates that a tenant-scoped request attempted
	// to access a document owned by another company.
	ErrCompanyScopeMismatch = errors.New("procurement: company scope mismatch")
)
