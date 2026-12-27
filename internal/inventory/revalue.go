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

// What has happened to a product in the warehouses of a company since a line of a stock card, that line included. The last
// column is the movement whose goods come back or arrive: a return names it, and the two halves of a transfer have one name.
const movedSince = `WITH start AS (SELECT MIN(k.id) AS id FROM inventory_cards k WHERE k.warehouse_id=$2 AND k.product_id=$3 AND k.tx_code=$4)
	SELECT k.tx_id,k.warehouse_id,k.tx_type,k.qty_in::text,k.qty_out::text,k.balance_qty::text,k.unit_cost::text,k.balance_cost::text,
		COALESCE(m.returns_tx_id,(SELECT o.id FROM inventory_tx o WHERE k.tx_type='TRANSFER' AND k.qty_in>0 AND k.tx_code LIKE '%-IN' AND o.code=LEFT(k.tx_code,-3)||'-OUT' AND o.company_id=$1),0)
	FROM branches b JOIN warehouses w ON w.branch_id=b.id JOIN inventory_cards k ON k.warehouse_id=w.id AND k.product_id=$3 AND k.id>=(SELECT id FROM start) JOIN inventory_tx m ON m.id=k.tx_id
	WHERE b.company_id=$1 ORDER BY k.id`

// LeftOfTx follows the value that a revaluation has added, as the average cost did: goods that leave take their part of it
// with them, goods that come back bring it, and a transfer takes it to another warehouse. It returns what is left in each
// warehouse of the company. What was sold or used up is not there, and what is between two warehouses is not either.
func (s *Service) LeftOfTx(ctx context.Context, dbtx pgx.Tx, companyID int64, in RevaluationInput) (map[int64]fx.Decimal, error) {
	rows, err := dbtx.Query(ctx, movedSince, companyID, in.WarehouseID, in.ProductID, in.Code)
	if err != nil {
		return nil, err
	}
	type movement struct {
		ID, WarehouseID                 int64
		Type                            string
		In, Out, Balance, Cost, Average string
		From                            int64
	}
	movements, err := pgx.CollectRows(rows, pgx.RowToStructByPos[movement])
	if err != nil {
		return nil, err
	}
	var none fx.Decimal
	left, average := map[int64]fx.Decimal{in.WarehouseID: in.Value}, map[int64]string{}
	each := map[int64]fx.Decimal{} // of the value, in one unit of what a movement took away
	for _, m := range movements {
		came, went, balance := none, none, none
		for text, number := range map[*string]*fx.Decimal{&m.In: &came, &m.Out: &went, &m.Balance: &balance} {
			if *number, err = fx.ParseDecimal(*text); err != nil {
				return nil, err
			}
		}
		before, value, one := balance.Add(went).Sub(came), left[m.WarehouseID], none
		if before.Cmp(none) > 0 {
			one = value.Div(before).Round(12)
		} else {
			value = none
		}
		if went.Cmp(none) > 0 {
			each[m.ID], value = one, value.Sub(one.Mul(went))
		}
		switch {
		case came.IsZero():
		case m.From != 0:
			value = value.Add(each[m.From].Mul(came))
		case m.Type == string(TransactionTypeAdjust) && m.Cost == average[m.WarehouseID]: // found, at the average cost
			value = value.Add(one.Mul(came))
		}
		if balance.Cmp(none) <= 0 {
			value = none
		}
		left[m.WarehouseID], average[m.WarehouseID] = value.Round(12), m.Average
	}
	for warehouse, value := range left {
		if value.Round(4).IsZero() {
			delete(left, warehouse)
		}
	}
	return left, nil
}
