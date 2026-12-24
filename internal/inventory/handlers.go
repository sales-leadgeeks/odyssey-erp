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
	// ReverseUnpostedDocument takes back what an earlier release booked for
	// the products of a document that it then failed to post.
	ReverseUnpostedDocument(ctx context.Context, tx pgx.Tx, number string, warehouseID int64, products []int64, actorID int64) error
}
