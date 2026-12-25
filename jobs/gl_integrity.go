package jobs

import (
	"context"
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/integrity"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TaskLedgerIntegrity looks for journal entries that should not be possible.
const TaskLedgerIntegrity = "accounting:integrity"

// HandleLedgerIntegrity checks all books and tells those who may close their periods.
func HandleLedgerIntegrity(logger *slog.Logger, pool *pgxpool.Pool, dispatcher integrity.Dispatcher) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		found, err := integrity.Watch(ctx, pool, dispatcher, shared.BusinessToday())
		if found > 0 {
			logger.Error("journal entries need attention", slog.Int64("count", found))
		}
		return err
	}
}
