package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// OpeningModule is the reference of the movements that brought the stock from before the company kept its books here.
const OpeningModule = "OPENING"

// ErrMovedBefore is returned for stock that is brought in with an earlier day, and has moved already: every movement
// since then would have to be counted again.
var ErrMovedBefore = errors.New("inventory: the product has moved in the warehouse")

func init() {
	shared.RegisterUserSafeMessage(ErrMovedBefore, "Ada barang yang sudah bergerak di gudang itu; saldo awal hanya dapat dibukukan sebelum gerakan lain / Some goods have moved in that warehouse already; opening stock can only be posted before anything else")
}

// PostOpeningTx brings in the stock of a day before today, on the caller's transaction and without the ledger. It takes
// only goods that have never moved in the warehouse, but with openings that were undone. Each input has a code of its own.
func (s *Service) PostOpeningTx(ctx context.Context, dbtx pgx.Tx, day time.Time, inputs []InboundInput) error {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return err
	}
	sorted := byPlace(inputs)
	if err := s.LockStockTx(ctx, dbtx, places(sorted)); err != nil {
		return err
	}
	if err := neverMoved(ctx, dbtx, places(sorted), ""); err != nil {
		return err
	}
	for i := range sorted {
		sorted[i].RefModule, sorted[i].at = OpeningModule, day
	}
	_, err = s.postInbounds(ctx, tx, sorted)
	return err
}

// UndoOpeningTx takes the stock of PostOpeningTx out again, on the same day. It needs the same inputs, of which nothing
// has moved, and gives the movements codes that end in -BACK.
func (s *Service) UndoOpeningTx(ctx context.Context, dbtx pgx.Tx, day time.Time, inputs []InboundInput) error {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return err
	}
	sorted := byPlace(inputs)
	if err := s.LockStockTx(ctx, dbtx, places(sorted)); err != nil {
		return err
	}
	if len(sorted) == 0 {
		return nil
	}
	if err := neverMoved(ctx, dbtx, places(sorted), sorted[0].RefID); err != nil {
		return err
	}
	for _, in := range sorted {
		balance, err := tx.GetBalanceForUpdate(ctx, in.WarehouseID, in.ProductID)
		if err != nil {
			return err
		}
		if _, err := s.postMovement(ctx, tx, balance, movementParams{Code: in.Code + "-BACK", WarehouseID: in.WarehouseID, ProductID: in.ProductID, QtyChange: -in.Qty, TxType: TransactionTypeAdjust,
			Note: in.Note, ActorID: in.ActorID, RefModule: OpeningModule, RefID: in.RefID, LotNumber: in.LotNumber, at: day}); err != nil {
			return err
		}
		if len(in.SerialNumbers) == 0 {
			continue
		}
		tag, err := dbtx.Exec(ctx, `UPDATE inventory_serials SET status='VOID',updated_at=NOW() WHERE product_id=$1 AND warehouse_id=$2 AND status='IN_STOCK' AND serial_number=ANY($3)`, in.ProductID, in.WarehouseID, in.SerialNumbers)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(in.SerialNumbers)) {
			return fmt.Errorf("%w: pieces of %s", ErrMovedBefore, in.Code)
		}
	}
	return nil
}

func byPlace(inputs []InboundInput) []InboundInput {
	sorted := slices.Clone(inputs)
	slices.SortStableFunc(sorted, func(a, b InboundInput) int {
		return cmp.Or(cmp.Compare(a.WarehouseID, b.WarehouseID), cmp.Compare(a.ProductID, b.ProductID))
	})
	return sorted
}

func places(sorted []InboundInput) []StockKey {
	keys := make([]StockKey, len(sorted))
	for i, in := range sorted {
		keys[i] = StockKey{in.WarehouseID, in.ProductID}
	}
	return slices.Compact(keys)
}

// neverMoved refuses goods with a movement that is no opening, or is one other than the given, unless that was undone.
// The caller has locked the balances.
func neverMoved(ctx context.Context, tx pgx.Tx, keys []StockKey, but string) error {
	warehouses, products := make([]int64, len(keys)), make([]int64, len(keys))
	for i, key := range keys {
		warehouses[i], products[i] = key.WarehouseID, key.ProductID
	}
	var code string
	err := tx.QueryRow(ctx, `SELECT t.code FROM UNNEST($1::bigint[],$2::bigint[]) k(warehouse_id,product_id) JOIN inventory_cards c ON c.warehouse_id=k.warehouse_id AND c.product_id=k.product_id JOIN inventory_tx t ON t.id=c.tx_id
		WHERE t.ref_module<>$3 OR t.ref_id::text<>$4 AND NOT EXISTS (SELECT 1 FROM inventory_tx b WHERE b.code=t.code||'-BACK') AND t.code NOT LIKE '%-BACK' LIMIT 1`, warehouses, products, OpeningModule, but).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", ErrMovedBefore, code)
}
