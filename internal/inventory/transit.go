package inventory

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Goods of a transfer order that have left one warehouse are in none until they arrive in the other. Their movements are
// adjustments that post nothing themselves; the order posts their value, and v_goods_in_transit lists them.

// TransferModule names the movements of transfer orders, and TransitModule their journals.
const (
	TransferModule = "TRANSFER_ORDER"
	TransitModule  = "DISTRIBUTION.TRANSFER"
)

// TransitKind is what happens to goods that are in no warehouse.
type TransitKind string

const (
	GoodsLeft    TransitKind = "OUT"
	GoodsArrived TransitKind = "IN"
	GoodsLost    TransitKind = "LOST"
)

// TransitStep is the value of goods of a transfer order that leave a warehouse, arrive in the other, or are given up.
type TransitStep struct {
	Kind       TransitKind
	TransferID int64
	Number     string
	Receipt    int // which one of the order, from 1
	From, To   int64
	Value      fx.Decimal
	ActorID    int64
}

// SourceID identifies the journal of the step.
func (s TransitStep) SourceID() uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "TRANSFER:%d:%s:%d", s.TransferID, s.Kind, s.Receipt))
}

// goodsInTransit values what is in no warehouse of a company, at what it cost where it left.
func goodsInTransit(ctx context.Context, db reader, companyID int64) ([]ValuationEntry, error) {
	rows, err := db.Query(ctx, `SELECT 0::bigint,'Dalam perjalanan / On the way',p.id,p.name,p.sku,SUM(g.qty)::float8,ROUND(SUM(g.value)/SUM(g.qty),4)::float8,SUM(g.value)::float8
		FROM v_goods_in_transit g JOIN products p ON p.id=g.product_id WHERE g.company_id=$1 GROUP BY p.id ORDER BY p.name,p.id`, companyID)
	if err != nil {
		return nil, fmt.Errorf("goods on their way: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ValuationEntry])
}
