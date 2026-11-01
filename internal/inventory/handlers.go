package inventory

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// IntegrationHandler receives inventory events for financial integration.
type IntegrationHandler interface {
	HandleInventoryAdjustmentPosted(ctx context.Context, evt AdjustmentPostedEvent) error
}

// TransactionalIntegrationHandler is the optional caller-transaction variant
// of IntegrationHandler. Only the caller-transaction entry points
// (PostAdjustmentTx, PostAdjustmentsTx) use it, so the stock movement, the
// caller's state change and the GL posting commit or roll back together;
// every other adjustment path keeps HandleInventoryAdjustmentPosted.
type TransactionalIntegrationHandler interface {
	HandleInventoryAdjustmentPostedTx(ctx context.Context, tx pgx.Tx, evt AdjustmentPostedEvent) error
}
