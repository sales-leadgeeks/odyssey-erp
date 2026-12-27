package orders

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// adjustmentPoster is the part of inventory.Service the adapter uses.
type adjustmentPoster interface {
	PostAdjustmentsTx(ctx context.Context, dbtx pgx.Tx, inputs []inventory.AdjustmentInput) ([]inventory.StockCardEntry, error)
	RecordAdjustmentAudit(ctx context.Context, input inventory.AdjustmentInput)
	CheckAvailability(ctx context.Context, warehouseID, productID int64) (float64, error)
	HeldSinceTx(ctx context.Context, tx pgx.Tx, companyID int64, codes []string) error
}

// InventoryAdapter adapts inventory.Service to the InventoryClient interface.
type InventoryAdapter struct {
	svc adjustmentPoster
}

// NewInventoryAdapter creates a new adapter.
func NewInventoryAdapter(svc *inventory.Service) *InventoryAdapter {
	return &InventoryAdapter{svc: svc}
}

// ReduceTx takes the items out of stock in the caller's transaction: one
// adjustment per item, posted by inventory.Service.PostAdjustmentsTx (all
// stock movements first, then their GL postings, on tx). Any failure returns
// the error and the caller's transaction rolls back every earlier item.
func (a *InventoryAdapter) ReduceTx(ctx context.Context, tx pgx.Tx, items []InventoryItem) error {
	_, err := a.svc.PostAdjustmentsTx(ctx, tx, adjustmentInputs(items, -1))
	return err
}

// RestockTx puts the items back into stock in the caller's transaction, as
// ReduceTx does.
func (a *InventoryAdapter) RestockTx(ctx context.Context, tx pgx.Tx, items []InventoryItem) error {
	_, err := a.svc.PostAdjustmentsTx(ctx, tx, adjustmentInputs(items, 1))
	return err
}

// AuditReduce records the audit of committed ReduceTx items.
func (a *InventoryAdapter) AuditReduce(ctx context.Context, items []InventoryItem) {
	for _, input := range adjustmentInputs(items, -1) {
		a.svc.RecordAdjustmentAudit(ctx, input)
	}
}

// AuditRestock records the audit of committed RestockTx items.
func (a *InventoryAdapter) AuditRestock(ctx context.Context, items []InventoryItem) {
	for _, input := range adjustmentInputs(items, 1) {
		a.svc.RecordAdjustmentAudit(ctx, input)
	}
}

// StillFreeTx implements the InventoryClient interface.
func (a *InventoryAdapter) StillFreeTx(ctx context.Context, tx pgx.Tx, companyID int64, items []InventoryItem) error {
	codes := make([]string, len(items))
	for i, item := range items {
		codes[i] = item.Code
	}
	return a.svc.HeldSinceTx(ctx, tx, companyID, codes)
}

// CheckAvailability implements the InventoryClient interface.
func (a *InventoryAdapter) CheckAvailability(ctx context.Context, warehouseID, productID int64) (float64, error) {
	return a.svc.CheckAvailability(ctx, warehouseID, productID)
}

// adjustmentInputs maps items to adjustments with the quantity signed by
// sign, sorted by (warehouse, product) so every caller locks stock balance
// rows in the same order.
func adjustmentInputs(items []InventoryItem, sign float64) []inventory.AdjustmentInput {
	inputs := make([]inventory.AdjustmentInput, 0, len(items))
	for _, item := range items {
		inputs = append(inputs, inventory.AdjustmentInput{
			WarehouseID: item.WarehouseID,
			ProductID:   item.ProductID,
			Qty:         sign * item.Quantity,
			CostOf:      item.CostOf,
			Code:        item.Code,
			Note:        item.Note,
			ActorID:     item.ActorID,
			RefModule:   item.RefModule,
			RefID:       item.RefID,
		})
	}
	sort.SliceStable(inputs, func(i, j int) bool {
		if inputs[i].WarehouseID != inputs[j].WarehouseID {
			return inputs[i].WarehouseID < inputs[j].WarehouseID
		}
		return inputs[i].ProductID < inputs[j].ProductID
	})
	return inputs
}
