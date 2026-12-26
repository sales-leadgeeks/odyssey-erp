package inventory

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// RevaluationInput adds a value to stock that stays where it is, such as the freight of goods that are there, or takes
// it out again when Value is below zero.
type RevaluationInput struct {
	Code                   string
	WarehouseID, ProductID int64
	Value                  fx.Decimal
	Note, RefModule, RefID string
	ActorID                int64
}

// Revaluation is what it has done.
type Revaluation struct {
	Quantity  fx.Decimal // the whole stock of the product there
	CostAdded fx.Decimal // to its average, below zero when it has fallen
	Changed   fx.Decimal // by how many cents that stock is worth more
}

// RevalueTx changes the average cost of stock in a transaction of the caller. The average is kept with four decimals, so
// what the stock is worth afterwards can differ from the value by a little: the caller posts Changed, and has to do
// something with the rest. Stock that is not there takes nothing. Whoever revalues several calls LockStockTx first.
func (s *Service) RevalueTx(ctx context.Context, dbtx pgx.Tx, in RevaluationInput) (Revaluation, error) {
	tx, err := s.onTx(dbtx)
	if err != nil {
		return Revaluation{}, err
	}
	balance, err := tx.GetBalanceForUpdate(ctx, in.WarehouseID, in.ProductID)
	if err != nil {
		return Revaluation{}, err
	}
	quantity, before := fx.Exact(balance.Qty), fx.Exact(balance.AvgCost)
	if quantity.Cmp(fx.Decimal{}) <= 0 {
		return Revaluation{}, nil
	}
	after := quantity.Mul(before).Add(in.Value).Div(quantity).Round(4)
	if after.Cmp(fx.Decimal{}) < 0 {
		after = fx.Decimal{}
	}
	done := Revaluation{Quantity: quantity, CostAdded: after.Sub(before), Changed: quantity.Mul(after).Round(2).Sub(quantity.Mul(before).Round(2))}
	if done.CostAdded.IsZero() {
		return done, nil
	}
	// On the stock card, whose last line has the average, and without a line of its own: nothing came or went.
	balance.AvgCost = after.Float64()
	card := StockCardEntry{TxCode: in.Code, TxType: TransactionTypeAdjust, PostedAt: time.Now(), BalanceQty: balance.Qty, UnitCost: balance.AvgCost, BalanceCost: balance.AvgCost, Note: in.Note}
	id, err := tx.InsertTransaction(ctx, Transaction{Code: in.Code, Type: card.TxType, WarehouseID: in.WarehouseID, RefModule: in.RefModule, RefID: in.RefID, Note: in.Note, PostedAt: card.PostedAt, CreatedBy: in.ActorID})
	if err != nil {
		return Revaluation{}, err
	}
	if err := tx.UpsertBalance(ctx, balance); err != nil {
		return Revaluation{}, err
	}
	return done, tx.InsertCardEntry(ctx, card, in.WarehouseID, in.ProductID, id)
}
