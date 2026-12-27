package orders

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// posterFake records what the adapter hands to inventory.Service.
type posterFake struct {
	posted  [][]inventory.AdjustmentInput
	txs     []pgx.Tx
	audited []inventory.AdjustmentInput
}

func (f *posterFake) PostAdjustmentsTx(_ context.Context, tx pgx.Tx, inputs []inventory.AdjustmentInput) ([]inventory.StockCardEntry, error) {
	f.posted = append(f.posted, inputs)
	f.txs = append(f.txs, tx)
	return make([]inventory.StockCardEntry, len(inputs)), nil
}

func (f *posterFake) RecordAdjustmentAudit(_ context.Context, input inventory.AdjustmentInput) {
	f.audited = append(f.audited, input)
}

func (*posterFake) CheckAvailability(context.Context, int64, int64) (float64, error) {
	return 1e9, nil
}

func (*posterFake) HeldSinceTx(context.Context, pgx.Tx, int64, []string) error { return nil }

// TestInventoryAdapterSortsItemsAndKeepsLineCodes: a delivery confirm through
// the real adapter posts one adjustment per line in a single
// PostAdjustmentsTx call on the status transaction, with a unique code per
// line, sorted by (warehouse, product), negative for a reduction; the audit
// covers the same adjustments after the commit.
func TestInventoryAdapterSortsItemsAndKeepsLineCodes(t *testing.T) {
	order := &DeliveryOrder{ID: 10, CompanyID: 1, SalesOrderID: 33, DocNumber: "DO-1", Status: StatusDraft, WarehouseID: 4,
		Lines: []Line{
			{ID: 7, ProductID: 9, QuantityToDeliver: 2, UnitPrice: 30},
			{ID: 8, ProductID: 5, QuantityToDeliver: 1, UnitPrice: 40},
			{ID: 9, ProductID: 9, QuantityToDeliver: 3, UnitPrice: 30},
		}}
	repo := &transitionRepo{returnRepoFake: returnRepoFake{delivery: order}}
	poster := &posterFake{}
	svc := NewService(repo)
	svc.SetInventory(&InventoryAdapter{svc: poster})

	_, err := svc.Confirm(context.Background(), 10, 1, 3)
	require.NoError(t, err)
	require.Len(t, poster.posted, 1, "one PostAdjustmentsTx call for the whole document")
	require.NotNil(t, poster.txs[0])

	inputs := poster.posted[0]
	codes := map[string]bool{}
	for _, in := range inputs {
		require.False(t, codes[in.Code], "duplicate code %s", in.Code)
		codes[in.Code] = true
		require.Less(t, in.Qty, 0.0, "a reduction is negative")
	}
	require.Equal(t, []int64{5, 9, 9}, []int64{inputs[0].ProductID, inputs[1].ProductID, inputs[2].ProductID}, "sorted by (warehouse, product), stable")
	require.Equal(t, []string{"DO-DO-1-C-8", "DO-DO-1-C-7", "DO-DO-1-C-9"}, []string{inputs[0].Code, inputs[1].Code, inputs[2].Code})
	require.Equal(t, inputs, poster.audited, "the committed adjustments are audited")
}

// TestAdjustmentInputsSortByWarehouseThenProduct: restock signs quantities
// positive and orders by warehouse first.
func TestAdjustmentInputsSortByWarehouseThenProduct(t *testing.T) {
	inputs := adjustmentInputs([]InventoryItem{
		{WarehouseID: 8, ProductID: 1, Quantity: 1, Code: "a"},
		{WarehouseID: 4, ProductID: 9, Quantity: 2, Code: "b"},
		{WarehouseID: 4, ProductID: 3, Quantity: 3, Code: "c"},
	}, 1)
	require.Equal(t, []string{"c", "b", "a"}, []string{inputs[0].Code, inputs[1].Code, inputs[2].Code})
	require.Equal(t, 3.0, inputs[0].Qty)
}
