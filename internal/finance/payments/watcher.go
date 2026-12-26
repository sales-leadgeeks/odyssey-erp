package payments

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
)

// Watcher asks providers what has become of payments that are on their way.
type Watcher struct {
	db       database
	payments *Coordinator
	done     func(context.Context) error // closes batches of which nothing is on its way any more
	logger   *slog.Logger
}

func NewWatcher(db database, coordinator *Coordinator, done func(context.Context) error, logger *slog.Logger) *Watcher {
	return &Watcher{db: db, payments: coordinator, done: done, logger: logger}
}

// onTheirWay takes the payments that nobody has asked about for the longest time. One that is just being handed over
// belongs to whoever does that.
const onTheirWay = `UPDATE payment_executions SET looked_at=NOW() WHERE id IN (
		SELECT id FROM payment_executions WHERE state IN ('SUBMITTED','AMBIGUOUS','PARTIALLY_SETTLED') AND (looked_at IS NULL OR looked_at<NOW()-INTERVAL '4 minutes') AND (state<>'AMBIGUOUS' OR updated_at<NOW()-INTERVAL '2 minutes')
		ORDER BY looked_at NULLS FIRST,id LIMIT 100 FOR UPDATE SKIP LOCKED)
	RETURNING company_id,connection_id,provider,object_type,object_id`

// Look asks about payments and books the answers. One that cannot be answered or booked does not stop the others: it is
// tried again the next time, and the scan for unresolved payments tells people about it.
func (w *Watcher) Look(ctx context.Context) error {
	rows, err := w.db.Query(ctx, onTheirWay)
	if err != nil {
		return err
	}
	references, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reference automation.ExternalReference, err error) {
		err = row.Scan(&reference.Connection.CompanyID, &reference.Connection.ConnectionID, &reference.Connection.Provider, &reference.ObjectType, &reference.ObjectID)
		return reference, err
	})
	if err != nil {
		return err
	}
	for _, reference := range references {
		if _, err := w.payments.Settle(ctx, reference); err != nil {
			w.logger.Warn("ask what has become of a payment", slog.Int64("company_id", reference.Connection.CompanyID), slog.String("payment", reference.ObjectID), slog.Any("error", err))
		}
	}
	return w.done(ctx)
}
