package inventory

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// IntegrationHandler receives inventory events for financial integration. It
// works on the transaction of the stock movement, so that stock, ledger and
// the document behind them are committed or rolled back together.
type IntegrationHandler interface {
	HandleInventoryAdjustmentPosted(ctx context.Context, tx pgx.Tx, evt AdjustmentPostedEvent) error
}
