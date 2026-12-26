package jobs

import (
	"context"
	"errors"
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TaskStockWatch looks after the stock once a day.
const TaskStockWatch = "inventory:watch"

// HandleStockWatch tells those who manage the stock what needs their attention.
func HandleStockWatch(logger *slog.Logger, pool *pgxpool.Pool, notifier inventory.Notifier) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		told, err := inventory.TellAboutExpiry(ctx, pool, notifier, shared.BusinessToday())
		if told > 0 {
			logger.Info("lots expire soon", slog.Int("count", told))
		}
		differ, failed := inventory.TellAboutDifferences(ctx, pool, notifier)
		if differ > 0 {
			logger.Warn("stock does not agree with its movements", slog.Int("count", differ))
		}
		return errors.Join(err, failed)
	}
}
