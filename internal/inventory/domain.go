package inventory

import (
	"errors"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TransactionType enumerates supported inventory movements.
type TransactionType string

const (
	// TransactionTypeIn represents an inbound movement.
	TransactionTypeIn TransactionType = "IN"
	// TransactionTypeOut represents an outbound movement.
	TransactionTypeOut TransactionType = "OUT"
	// TransactionTypeTransfer used for transfer meta records.
	TransactionTypeTransfer TransactionType = "TRANSFER"
	// TransactionTypeAdjust indicates manual adjustments.
	TransactionTypeAdjust TransactionType = "ADJUST"
)

// Transaction models the header of inventory transaction.
type Transaction struct {
	ID          int64
	Code        string
	Type        TransactionType
	WarehouseID int64
	RefModule   string
	RefID       string
	Note        string
	PostedAt    time.Time
	CreatedBy   int64
	ReturnsTxID int64 // the movement whose goods come back
	CreatedAt   time.Time
}

// TransactionLine models each product movement line.
type TransactionLine struct {
	ID             int64
	TransactionID  int64
	ProductID      int64
	Qty            float64
	UnitCost       float64
	SrcWarehouseID int64
	DstWarehouseID int64
	LotID          int64
	LotAssumed     bool // nobody said which lot it was
}

// Balance summarises stock in warehouse per product.
type Balance struct {
	WarehouseID int64
	ProductID   int64
	Qty         float64
	AvgCost     float64
	UpdatedAt   time.Time
}

// StockCardEntry describes inventory card entry for reports.
type StockCardEntry struct {
	TxCode      string
	TxType      TransactionType
	PostedAt    time.Time
	QtyIn       float64
	QtyOut      float64
	BalanceQty  float64
	UnitCost    float64
	BalanceCost float64
	Note        string
	costBefore  float64 // average cost before the movement
}

// AdjustmentInput describes request to adjust stock.
type AdjustmentInput struct {
	Code        string
	WarehouseID int64
	ProductID   int64
	Qty         float64
	UnitCost    float64
	Note        string
	ActorID     int64
	RefModule   string
	RefID       string
	// SkipIntegration is for operational flows that use inventory movements as
	// a physical sub-ledger and post their own accounting entry in the caller's
	// transaction (for example, manufacturing WIP).
	SkipIntegration bool
	// OfHolds are quality holds that the goods are on and that do not keep them: somebody has decided about them.
	OfHolds []int64
	// LedgerAmount is what the journal is about where Qty at its cost, rounded, is not: goods that come back one by one
	// add up to what they left with. Only the journals of maintenance ask for it.
	LedgerAmount *float64
	// CostFromStock values a positive quantity without a UnitCost at the
	// average cost of the stock it joins, and refuses it when there is none.
	// Without it such a quantity is booked at zero.
	CostFromStock bool
	// CostOf is the code of the movement whose goods come back: they return at
	// the cost at which they left. With a negative quantity it is the receipt
	// whose goods go back to the supplier: they leave at the average cost, as
	// everything does, and the ledger gets the cost of the receipt as well,
	// or UnitCost if there is no such movement.
	CostOf string
	// ReceiptValue is what such goods cost the supplier together, where Qty at that cost, rounded, is not.
	ReceiptValue *fx.Decimal
	// LotNumber is the lot that somebody named, empty when nobody did. Goods
	// that are added to a lot new to the warehouse open it with ExpiryDate.
	LotNumber  string
	ExpiryDate *time.Time
	// Destination is the warehouse that goods leave for. A quality hold that keeps them there as well lets them go.
	Destination int64
	// SkipHoldCheck is set only by PostStockTake; a stock take records what is
	// physically there and must not be blocked by a hold.
	SkipHoldCheck bool
}

// TransferInput describes transfer request between warehouses.
type TransferInput struct {
	Code         string
	ProductID    int64
	Qty          float64
	SrcWarehouse int64
	DstWarehouse int64
	LotNumber    string // that somebody named
	Note         string
	ActorID      int64
	RefModule    string
	RefID        string
}

// InboundInput is used for GRN posting.
type InboundInput struct {
	Code          string
	WarehouseID   int64
	ProductID     int64
	Qty           float64
	UnitCost      float64
	Value         *fx.Decimal // what they cost together, exactly; nil is Qty times UnitCost
	Note          string
	ActorID       int64
	RefModule     string
	RefID         string
	LotNumber     string
	ExpiryDate    *time.Time
	SerialNumbers []string
	at            time.Time // of the movement; zero is now. Only PostOpeningTx gives another
}

// ProductTraceability determines how a product must be received and valued.
type ProductTraceability struct {
	CostMethod  string
	TrackBatch  bool
	TrackSerial bool
}

// InventoryLot is a traceable received batch at a warehouse.
type InventoryLot struct {
	ID          int64
	ProductID   int64
	WarehouseID int64
	LotNumber   string
	ExpiryDate  *time.Time
	ReceivedAt  time.Time
	QtyOnHand   float64
	UnitCost    float64
	Estimated   bool    // nobody has counted it since goods left that nobody named the lot of
	Held        float64 // so much of it is on hold
}

// StockCardFilter filters card entries.
type StockCardFilter struct {
	WarehouseID int64
	ProductID   int64
	From        time.Time
	To          time.Time
	Limit       int
}

// StockAdjustmentStatus defines the state of an adjustment document.
type StockAdjustmentStatus string

const (
	StockAdjustmentStatusDraft     StockAdjustmentStatus = "DRAFT"
	StockAdjustmentStatusPosted    StockAdjustmentStatus = "POSTED"
	StockAdjustmentStatusCancelled StockAdjustmentStatus = "CANCELLED"
)

// StockAdjustment represents a manual inventory adjustment document.
type StockAdjustment struct {
	ID            int64
	UUID          string
	Number        string
	WarehouseID   int64
	Status        StockAdjustmentStatus
	Note          string
	AdjustmentAt  time.Time
	CreatedBy     int64
	PostedBy      int64
	PostedAt      time.Time
	CreatedAt     time.Time
	CreatorEmail  string
	WarehouseName string
	Lines         []StockAdjustmentLine
}

// StockAdjustmentLine represents a single item change in an adjustment.
type StockAdjustmentLine struct {
	ID           int64
	AdjustmentID int64
	ProductID    int64
	ProductName  string
	Qty          float64
	UnitCost     *float64 // nil: the average cost
	Note         string
	LotNumber    string
	ExpiryDate   *time.Time
}

// StockTakeStatus defines the state of a stock take session.
type StockTakeStatus string

const (
	StockTakeStatusDraft     StockTakeStatus = "DRAFT"
	StockTakeStatusPosted    StockTakeStatus = "POSTED"
	StockTakeStatusCancelled StockTakeStatus = "CANCELLED"
)

// StockTake represents a physical inventory count session.
type StockTake struct {
	ID            int64
	UUID          string
	Number        string
	WarehouseID   int64
	Status        StockTakeStatus
	Note          string
	TakenAt       time.Time
	CreatedBy     int64
	PostedBy      int64
	PostedAt      time.Time
	CreatedAt     time.Time
	CreatorEmail  string
	WarehouseName string
	Lines         []StockTakeLine
}

// StockTakeLine represents a count for a specific product.
type StockTakeLine struct {
	ID          int64
	StockTakeID int64
	ProductID   int64
	ProductName string
	SystemQty   float64
	PhysicalQty float64
	VarianceQty float64
	UnitCost    *float64 // of goods found; nil takes the average cost
	Note        string
}

// ValuationEntry for stock valuation reports.
type ValuationEntry struct {
	WarehouseID   int64
	WarehouseName string
	ProductID     int64
	ProductName   string
	SKU           string
	Qty           float64
	AvgCost       float64
	TotalValue    float64
}

// ReorderAlert models products below min stock.
type ReorderAlert struct {
	ProductID           int64
	ProductName         string
	SKU                 string
	MinStock            float64
	WarehouseID         int64
	WarehouseName       string
	CurrentQty          float64
	Coming              float64 // on its way from another warehouse
	ReorderTarget       float64
	PreferredSupplierID int64
}

// CreateStockTakeInput for new session.
type CreateStockTakeInput struct {
	WarehouseID int64
	Note        string
	TakenAt     time.Time
	CreatedBy   int64
}

// AddStockTakeLineInput for session items.
type AddStockTakeLineInput struct {
	CompanyID   int64
	StockTakeID int64
	ProductID   int64
	PhysicalQty float64
	UnitCost    *float64 // of goods found; nil takes the average cost
	Note        string
}

type StockTakeInsert struct {
	Number      string
	WarehouseID int64
	Status      StockTakeStatus
	Note        string
	TakenAt     time.Time
	CreatedBy   int64
}

type StockTakeLineInsert struct {
	CompanyID   int64
	StockTakeID int64
	ProductID   int64
	SystemQty   float64
	PhysicalQty float64
	UnitCost    *float64
	Note        string
}

// DocumentPosting turns a draft stock document into a posted one.
type DocumentPosting struct {
	CompanyID int64
	ID        int64
	PostedBy  int64
	PostedAt  time.Time
}

type AdjustmentInsert struct {
	Number       string
	WarehouseID  int64
	Status       StockAdjustmentStatus
	Note         string
	AdjustmentAt time.Time
	CreatedBy    int64
}

type AdjustmentLineInsert struct {
	CompanyID    int64
	AdjustmentID int64
	ProductID    int64
	Qty          float64
	UnitCost     *float64
	Note         string
	LotNumber    string
	ExpiryDate   *time.Time
}

type StockBalanceQuery struct {
	WarehouseID int64
	ProductID   int64
}

type StockBalanceResult struct {
	WarehouseID int64
	ProductID   int64
	Qty         float64
	AvgCost     float64
	UpdatedAt   time.Time
}

type InboundHistoryRow struct {
	Qty      float64
	UnitCost float64
	PostedAt time.Time
}

// ErrNegativeStock triggered when movement would result negative qty.
var ErrNegativeStock = errors.New("inventory: negative stock not allowed")

// ErrInvalidQuantity indicates invalid qty.
var ErrInvalidQuantity = errors.New("inventory: quantity must be non zero")

// ErrInvalidUnitCost indicates invalid cost value.
var ErrInvalidUnitCost = errors.New("inventory: unit cost must be >= 0")

// ErrCostUnknown refuses goods that would enter stock without a value.
var ErrCostUnknown = errors.New("inventory: unit cost unknown")

// ErrDraftWithoutCost refuses a draft of an earlier release. A new line has to
// state its cost when none is known.
var ErrDraftWithoutCost = errors.New("inventory: draft line without a cost")

// ErrSameWarehouse refuses a transfer that goes nowhere.
var ErrSameWarehouse = errors.New("inventory: source and destination warehouse must differ")

// ErrNoLines refuses to post an empty document.
var ErrNoLines = errors.New("inventory: document has no lines")

// ErrNotDraft refuses a change to a stock document that is no longer a draft.
var ErrNotDraft = errors.New("inventory: document is not a draft")

func init() {
	shared.RegisterUserSafeMessage(ErrNegativeStock, "Stok di gudang ini tidak cukup / There is not enough stock in this warehouse")
	shared.RegisterUserSafeMessage(ErrInvalidQuantity, "The quantity cannot be zero.")
	shared.RegisterUserSafeMessage(ErrInvalidUnitCost, "The unit cost must be a number, and not a negative one.")
	shared.RegisterUserSafeMessage(ErrCostUnknown, "The cost of this product is not known. Enter its unit cost, 0 if it has no value.")
	shared.RegisterUserSafeMessage(ErrDraftWithoutCost, "The cost of a product on this document is not known, and its lines cannot be changed. Make a new adjustment and enter the unit cost there.")
	shared.RegisterUserSafeMessage(ErrSameWarehouse, "Choose two different warehouses.")
	shared.RegisterUserSafeMessage(ErrNoLines, "Add at least one product first.")
	shared.RegisterUserSafeMessage(ErrNotDraft, "This document has been posted or cancelled already.")
}
