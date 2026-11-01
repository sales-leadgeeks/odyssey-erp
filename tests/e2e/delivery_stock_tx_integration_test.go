//go:build integration

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// deliveryStockTxStock is the stock and average cost each test product starts
// with in the company's warehouse.
const deliveryStockTxStock = 50.0

// newDeliveryStockTxService builds the delivery service the way
// internal/delivery/routes.go does under cmd/odyssey: the real inventory
// service (audit, idempotency, ledger hooks) behind the inventory adapter.
// The o2c fixture's own delivery service has no inventory client.
func newDeliveryStockTxService(p *pgxpool.Pool) *deliveryorders.Service {
	inv := inventory.NewService(inventory.NewRepository(p), shared.NewAuditLogger(p), shared.NewIdempotencyStore(p), inventory.ServiceConfig{}, rc11LedgerHooks(p))
	svc := deliveryorders.NewService(deliveryorders.NewRepository(p))
	svc.SetInventory(deliveryorders.NewInventoryAdapter(inv))
	return svc
}

// deliveryStockTxSetup creates, for company B of a fresh o2c fixture, a
// CONFIRMED two-line sales order (B's own product and the shared product, so
// the two lines move different stock rows), seeds stock for both products and
// creates a DRAFT delivery order for both lines.
func deliveryStockTxSetup(t *testing.T) (*pgxpool.Pool, o2cFixture, int64, []int64) {
	t.Helper()
	p, f := newO2CFixture(t)
	ctx := context.Background()
	for _, productID := range []int64{f.B.ProductID, f.SharedProductID} {
		_, err := p.Exec(ctx, `INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3,100)`, f.B.WarehouseID, productID, deliveryStockTxStock)
		require.NoError(t, err)
	}
	soID, lineIDs := f.createSalesOrder(t, p, f.B,
		o2cLine{ProductID: f.B.ProductID, Qty: 5, UnitPrice: 100},
		o2cLine{ProductID: f.SharedProductID, Qty: 3, UnitPrice: 50})
	doID := f.createDeliveryOrder(t, p, f.B, soID, map[int64]float64{lineIDs[0]: 4, lineIDs[1]: 2})
	return p, f, doID, []int64{f.B.ProductID, f.SharedProductID}
}

func deliveryStockTxQty(t *testing.T, p *pgxpool.Pool, warehouseID, productID int64) float64 {
	t.Helper()
	var qty float64
	require.NoError(t, p.QueryRow(context.Background(), `SELECT qty::float8 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, warehouseID, productID).Scan(&qty))
	return qty
}

// deliveryStockTxMovements returns the inventory_tx codes of ref_module with
// the given code prefix, in id order. (inventory_tx.ref_id is a UUID column
// and the delivery ids are not UUIDs, so the document is found by its code.)
func deliveryStockTxMovements(t *testing.T, p *pgxpool.Pool, refModule, codePrefix string) []string {
	t.Helper()
	rows, err := p.Query(context.Background(), `SELECT code FROM inventory_tx WHERE ref_module=$1 AND code LIKE $2 ORDER BY id`, refModule, codePrefix+"%")
	require.NoError(t, err)
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var code string
		require.NoError(t, rows.Scan(&code))
		codes = append(codes, code)
	}
	require.NoError(t, rows.Err())
	return codes
}

// deliveryStockTxJournal reports whether a posted journal is linked to the
// source key the inventory adjustment hook derives for the movement.
func deliveryStockTxJournal(t *testing.T, p *pgxpool.Pool, module, key string) bool {
	t.Helper()
	var n int
	require.NoError(t, p.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM source_links sl JOIN journal_entries je ON je.id = sl.je_id WHERE sl.module=$1 AND sl.ref_id=$2`,
		module, uuid.NewSHA1(uuid.Nil, []byte(key))).Scan(&n))
	return n == 1
}

// deliveryStockTxProductOf maps an inventory_tx code to the product of its
// single line.
func deliveryStockTxProductOf(t *testing.T, p *pgxpool.Pool, code string) int64 {
	t.Helper()
	var productID int64
	require.NoError(t, p.QueryRow(context.Background(), `SELECT l.product_id FROM inventory_tx_lines l JOIN inventory_tx x ON x.id = l.tx_id WHERE x.code=$1`, code).Scan(&productID))
	return productID
}

// TestDeliveryStockTxConfirmCancelTwoLines: confirming a two-line delivery
// order moves stock for both lines with one inventory_tx row (distinct code)
// and one GL journal per line; cancelling it returns both. Before the fix
// every line of a document shared the code DO-<doc>-C, so the second line's
// movement failed on inventory_tx.code (23505) after the order was already
// CONFIRMED and line 1's stock had already moved.
func TestDeliveryStockTxConfirmCancelTwoLines(t *testing.T) {
	p, f, doID, products := deliveryStockTxSetup(t)
	ctx := context.Background()
	svc := newDeliveryStockTxService(p)

	do, err := svc.Confirm(ctx, doID, f.B.ID, f.B.UserID)
	require.NoError(t, err, "a two-line delivery order must confirm")
	require.Equal(t, deliveryorders.StatusConfirmed, do.Status)
	require.InDelta(t, deliveryStockTxStock-4, deliveryStockTxQty(t, p, f.B.WarehouseID, products[0]), 1e-9)
	require.InDelta(t, deliveryStockTxStock-2, deliveryStockTxQty(t, p, f.B.WarehouseID, products[1]), 1e-9)

	prefix := "DO-" + do.DocNumber
	confirmCodes := deliveryStockTxMovements(t, p, "DELIVERY", prefix+"-C")
	require.Len(t, confirmCodes, 2, "one movement per line")
	require.NotEqual(t, confirmCodes[0], confirmCodes[1], "each line has its own code")
	for _, code := range confirmCodes {
		require.True(t, deliveryStockTxJournal(t, p, "INVENTORY.ADJUSTMENT", fmt.Sprintf("ADJ:%s:%d", code, deliveryStockTxProductOf(t, p, code))),
			"the confirm movement %s must have its GL journal", code)
	}

	do, err = svc.Cancel(ctx, doID, f.B.ID, deliveryorders.CancelRequest{Reason: "customer changed the order", CancelledBy: f.B.UserID})
	require.NoError(t, err)
	require.Equal(t, deliveryorders.StatusCancelled, do.Status)
	require.InDelta(t, deliveryStockTxStock, deliveryStockTxQty(t, p, f.B.WarehouseID, products[0]), 1e-9)
	require.InDelta(t, deliveryStockTxStock, deliveryStockTxQty(t, p, f.B.WarehouseID, products[1]), 1e-9)

	cancelCodes := deliveryStockTxMovements(t, p, "DELIVERY", prefix+"-X")
	require.Len(t, cancelCodes, 2, "one reversal per line")
	require.NotEqual(t, cancelCodes[0], cancelCodes[1])
	for _, code := range cancelCodes {
		require.True(t, deliveryStockTxJournal(t, p, "INVENTORY.ADJUSTMENT", fmt.Sprintf("ADJ:%s:%d", code, deliveryStockTxProductOf(t, p, code))),
			"the cancel movement %s must have its GL journal", code)
	}

	var audits int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE entity='inventory_tx' AND actor_id=$1 AND meta->>'note' IN ($2,$3)`,
		f.B.UserID, "Delivery "+do.DocNumber+" Confirmed", "Delivery "+do.DocNumber+" Cancelled").Scan(&audits))
	require.Equal(t, 4, audits, "one committed-movement audit per line per movement")
}

// TestDeliveryStockTxReturnConfirmCancelTwoLines: confirming a two-line
// return restocks both lines (one inventory_tx row with a distinct code and a
// GL journal each) and cancelling it reverses both.
func TestDeliveryStockTxReturnConfirmCancelTwoLines(t *testing.T) {
	p, f, doID, products := deliveryStockTxSetup(t)
	ctx := context.Background()
	svc := newDeliveryStockTxService(p)

	_, err := svc.Confirm(ctx, doID, f.B.ID, f.B.UserID)
	require.NoError(t, err)
	_, err = svc.MarkInTransit(ctx, doID, f.B.ID, deliveryorders.MarkInTransitRequest{UpdatedBy: f.B.UserID})
	require.NoError(t, err)
	_, err = svc.MarkDelivered(ctx, doID, f.B.ID, deliveryorders.MarkDeliveredRequest{DeliveredAt: time.Now(), UpdatedBy: f.B.UserID})
	require.NoError(t, err)
	shipped := []float64{deliveryStockTxStock - 4, deliveryStockTxStock - 2}

	returnID := f.createReturn(t, p, f.B, doID)
	rdo, err := svc.ConfirmReturnDeliveryOrder(ctx, returnID, f.B.ID, f.B.UserID)
	require.NoError(t, err, "a two-line return must confirm")
	require.Equal(t, deliveryorders.ReturnStatusConfirmed, rdo.Status)
	require.InDelta(t, deliveryStockTxStock, deliveryStockTxQty(t, p, f.B.WarehouseID, products[0]), 1e-9)
	require.InDelta(t, deliveryStockTxStock, deliveryStockTxQty(t, p, f.B.WarehouseID, products[1]), 1e-9)

	prefix := "RDO-" + rdo.Number
	confirmCodes := deliveryStockTxMovements(t, p, "RETURN_DELIVERY", prefix+"-C")
	require.Len(t, confirmCodes, 2, "one restock per return line")
	require.NotEqual(t, confirmCodes[0], confirmCodes[1])
	for _, code := range confirmCodes {
		require.True(t, deliveryStockTxJournal(t, p, "SALES.RETURN_INVENTORY", fmt.Sprintf("RETURN:%d:%s:%d", returnID, code, deliveryStockTxProductOf(t, p, code))),
			"the return restock %s must have its GL journal", code)
	}

	rdo, err = svc.CancelReturnDeliveryOrder(ctx, returnID, f.B.ID, f.B.UserID, "return booked in error")
	require.NoError(t, err)
	require.Equal(t, deliveryorders.ReturnStatusCancelled, rdo.Status)
	require.InDelta(t, shipped[0], deliveryStockTxQty(t, p, f.B.WarehouseID, products[0]), 1e-9)
	require.InDelta(t, shipped[1], deliveryStockTxQty(t, p, f.B.WarehouseID, products[1]), 1e-9)

	cancelCodes := deliveryStockTxMovements(t, p, "RETURN_DELIVERY", prefix+"-X")
	require.Len(t, cancelCodes, 2, "one reversal per return line")
	require.NotEqual(t, cancelCodes[0], cancelCodes[1])
	for _, code := range cancelCodes {
		require.True(t, deliveryStockTxJournal(t, p, "SALES.RETURN_INVENTORY", fmt.Sprintf("RETURN:%d:%s:%d", returnID, code, deliveryStockTxProductOf(t, p, code))),
			"the return reversal %s must have its GL journal", code)
	}
}

// TestDeliveryStockTxReturnReadsLines is the regression test for the return
// line read: getReturnLines selected products.code, but the column is
// products.sku, so reading any return with lines failed with SQLSTATE 42703.
func TestDeliveryStockTxReturnReadsLines(t *testing.T) {
	p, f, doID, _ := deliveryStockTxSetup(t)
	ctx := context.Background()
	f.deliverDeliveryOrder(t, f.B, doID)
	returnID := f.createReturn(t, p, f.B, doID)

	rdo, err := newDeliveryStockTxService(p).GetReturnByID(ctx, returnID, f.B.ID)
	require.NoError(t, err)
	require.Len(t, rdo.Lines, 2)
	for _, line := range rdo.Lines {
		var sku string
		require.NoError(t, p.QueryRow(ctx, `SELECT sku FROM products WHERE id=$1`, line.ProductID).Scan(&sku))
		require.Equal(t, sku, line.ProductCode, "a return line carries the product's sku as its code")
	}
}
