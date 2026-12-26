package cmms

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

var (
	errNotIssued     = shared.NewValidationError("", "Suku cadang ini belum dikeluarkan / This part has not been issued")
	errOrderClosed   = shared.NewValidationError("", "Perintah kerja ini sudah ditutup / This work order has been closed")
	errReturned      = shared.NewValidationError("", "Isi berapa yang kembali, tidak lebih dari yang belum kembali / Enter how much comes back, not more than what has not come back")
	errStockQuantity = shared.NewValidationError("", "Jumlah barang dari stok paling banyak empat angka di belakang koma / A quantity from the stock has four decimals at most")
)

// StockPort moves goods in the transaction of the caller. *inventory.Service does.
type StockPort interface {
	PostAdjustmentTx(ctx context.Context, tx pgx.Tx, input inventory.AdjustmentInput) (inventory.StockCardEntry, error)
	RecordAdjustmentAudit(ctx context.Context, input inventory.AdjustmentInput)
}

// MoveStock lets a part that is linked to a product and a warehouse leave the stock when it is issued, at the cost of
// the stock. The profile v0.10-core leaves that out, because its certification describes a catalogue that moves nothing.
func (s *Service) MoveStock(stock StockPort) { s.stock = stock }

func checkStockQuantity(quantity float64) error {
	if exact := fx.Exact(quantity); exact.Round(4).Cmp(exact) != 0 {
		return errStockQuantity
	}
	return nil
}

// newPartMovement is a code for the movement with which a part leaves the stock. The first one is taken when the part has
// left and come back before: migration 000230, undone and applied again, lets it be issued again.
func newPartMovement(ctx context.Context, tx pgx.Tx, usageID int64) (string, error) {
	for n := 1; ; n++ {
		code := fmt.Sprintf("CMMS-PART-%d", usageID)
		if n > 1 {
			code = fmt.Sprintf("%s-%d", code, n)
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM inventory_tx WHERE code=$1)`, code).Scan(&taken); err != nil || !taken {
			return code, err
		}
	}
}

// changePart changes a part of a work order while nobody else changes either of them, and returns it as it is then.
func (s *Service) changePart(ctx context.Context, id, companyID, actorID int64, change func(tx pgx.Tx, order WorkOrder, usage WorkOrderSparePart) error) (WorkOrderSparePart, error) {
	if actorID <= 0 {
		return WorkOrderSparePart{}, errActorRequired
	}
	if companyID <= 0 {
		return WorkOrderSparePart{}, errors.New("cmms: company id required")
	}
	var usage WorkOrderSparePart
	err := pgx.BeginFunc(ctx, s.pool(), func(tx pgx.Tx) error {
		var order WorkOrder
		err := tx.QueryRow(ctx, `SELECT o.id,o.number,o.status FROM work_order_spare_parts u JOIN work_orders o ON o.id=u.work_order_id WHERE u.id=$1 AND o.company_id=$2 FOR SHARE OF o FOR UPDATE OF u`, id, companyID).
			Scan(&order.ID, &order.Number, &order.Status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSparePartUsageNotFound
		}
		if err != nil {
			return err
		}
		repo := Repository{queries: sqlc.New(tx)}
		if usage, err = repo.GetWorkOrderSparePart(ctx, id, companyID); err != nil {
			return err
		}
		return change(tx, order, usage)
	})
	if err != nil {
		return usage, err
	}
	return s.repo.GetWorkOrderSparePart(ctx, id, companyID)
}

// IssueSparePart hands a part of an open work order out. One that comes from the stock leaves it now, with its journal;
// for any other part the typed cost stays. A part that has been issued is returned with ErrSparePartAlreadyIssued.
func (s *Service) IssueSparePart(ctx context.Context, id, companyID, actorID int64) (WorkOrderSparePart, error) {
	var moved inventory.AdjustmentInput
	usage, err := s.changePart(ctx, id, companyID, actorID, func(tx pgx.Tx, order WorkOrder, usage WorkOrderSparePart) error {
		if usage.IssuedAt != nil {
			return ErrSparePartAlreadyIssued
		}
		if !workOrderOpen(order.Status) {
			return ErrWorkOrderNotOpen
		}
		if s.stock == nil || !usage.Stocked {
			_, err := tx.Exec(ctx, `UPDATE work_order_spare_parts SET issued_at=NOW(),issued_by=$2 WHERE id=$1`, id, actorID)
			return err
		}
		if err := checkStockQuantity(usage.Quantity); err != nil {
			return err
		}
		code, err := newPartMovement(ctx, tx, id)
		if err != nil {
			return err
		}
		moved = inventory.AdjustmentInput{Code: code, Qty: -usage.Quantity, Note: "Work order " + order.Number, ActorID: actorID, RefModule: "MAINTENANCE"}
		if err := tx.QueryRow(ctx, `UPDATE work_order_spare_parts u SET issued_at=NOW(),issued_by=$2,movement=$3,product_id=p.product_id,warehouse_id=p.warehouse_id
			FROM spare_parts p WHERE u.id=$1 AND p.id=u.spare_part_id RETURNING u.product_id,u.warehouse_id`, id, actorID, code).Scan(&moved.ProductID, &moved.WarehouseID); err != nil {
			return err
		}
		left, err := s.stock.PostAdjustmentTx(ctx, tx, moved)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE work_order_spare_parts SET unit_cost=$2::float8,total_cost=$3::float8 WHERE id=$1`, id, left.UnitCost, fx.Product(usage.Quantity, left.UnitCost, 2))
		return err
	})
	if err != nil {
		return usage, err
	}
	s.recordPart(ctx, actorID, companyID, "issue", usage, moved)
	return usage, nil
}

// ReturnSparePart takes back what a work order did not need, also after it was completed or cancelled. What left the
// stock goes back to where it was, at the cost at which it left.
func (s *Service) ReturnSparePart(ctx context.Context, id, companyID, actorID int64, quantity float64) (WorkOrderSparePart, error) {
	var moved inventory.AdjustmentInput
	usage, err := s.changePart(ctx, id, companyID, actorID, func(tx pgx.Tx, order WorkOrder, usage WorkOrderSparePart) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		switch {
		case usage.IssuedAt == nil:
			return errNotIssued
		case order.Status == WorkOrderStatusClosed:
			return errOrderClosed
		case !(quantity > 0) || quantity > usage.Quantity || fx.Exact(quantity).Cmp(fx.Exact(usage.Left())) > 0:
			return errReturned
		}
		returned := fx.Exact(usage.Returned).Add(fx.Exact(quantity))
		allBack := strconv.FormatFloat(returned.Float64(), 'f', -1, 64)
		// By what is still out and not return by return, so that all of them add up to what left.
		total := fx.Product(fx.Exact(usage.Quantity).Sub(returned).Float64(), usage.UnitCost, 2)
		if usage.ProductID != nil {
			if err := checkStockQuantity(quantity); err != nil {
				return err
			}
			if s.stock == nil {
				return errors.New("cmms: the part came from the stock, which this release profile does not move")
			}
			amount := fx.Exact(usage.TotalCost).Sub(fx.Exact(total)).Float64()
			// More comes back each time, so the code is another one.
			moved = inventory.AdjustmentInput{Code: usage.Movement + "-BACK-" + allBack, CostOf: usage.Movement, WarehouseID: *usage.WarehouseID, ProductID: *usage.ProductID, Qty: quantity, LedgerAmount: &amount,
				Note: "Work order " + order.Number, ActorID: actorID, RefModule: "MAINTENANCE"}
			if _, err := s.stock.PostAdjustmentTx(ctx, tx, moved); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE work_order_spare_parts SET returned_quantity=$2::numeric,total_cost=$3::float8 WHERE id=$1`, id, allBack, total)
		return err
	})
	if err != nil {
		return usage, err
	}
	s.recordPart(ctx, actorID, companyID, "return", usage, moved)
	return usage, nil
}

func (s *Service) recordPart(ctx context.Context, actorID, companyID int64, action string, usage WorkOrderSparePart, moved inventory.AdjustmentInput) {
	meta := map[string]any{"company_id": companyID, "work_order_id": usage.WorkOrderID, "quantity": usage.Quantity, "returned": usage.Returned, "total_cost": usage.TotalCost}
	if moved.Code != "" {
		meta["movement"] = moved.Code
		s.stock.RecordAdjustmentAudit(ctx, moved)
	}
	s.record(ctx, actorID, AuditEntityWorkOrderSparePart, action, usage.ID, meta)
}
