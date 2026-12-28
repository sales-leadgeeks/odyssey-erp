package inventory

import (
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// AdjustmentPostedEvent represents an inventory adjustment ready for ledger posting.
type AdjustmentPostedEvent struct {
	Code        string
	WarehouseID int64
	ProductID   int64
	Qty         float64
	UnitCost    float64
	// ReceiptCost is the unit cost at which goods came that go back to the
	// supplier, the same as UnitCost where it is not known.
	ReceiptCost float64
	// ReceiptValue is that of all of them, nil where it is Qty at ReceiptCost.
	ReceiptValue *fx.Decimal
	// BalanceQty and BalanceCost are what the warehouse has of the product after the movement, and its average cost.
	BalanceQty, BalanceCost float64
	// CostBefore is the average cost before the movement.
	CostBefore float64
	// LedgerAmount is that of AdjustmentInput.
	LedgerAmount *float64
	// ReturnOf is the code of the movement whose goods come back.
	ReturnOf  string
	PostedAt  time.Time
	RefModule string
	RefID     string
	// ActorID is the user who posted the movement (AdjustmentInput.ActorID).
	// A journal posted on the caller's transaction records it as posted_by
	// and as the actor of its in-transaction audit row.
	ActorID int64
}
