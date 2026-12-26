package main

import (
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/marketplace"
	"github.com/odyssey-erp/odyssey-erp/internal/sales"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// wireMarketplace has the orders of shops stored under the profile that has pages for them, also those that were held
// before. Elsewhere they are held; see marketplace.Park.
func wireMarketplace(news marketplace.Registrar, profile app.ReleaseProfile, pool *pgxpool.Pool, shops *connectors.Service, logger *slog.Logger) {
	if profile != app.ReleaseProfileFull {
		marketplace.Park(news, logger)
		return
	}
	marketplace.NewReceiver(pool, shops).Register(news)
}

// marketplaceTask works for the shops every three minutes. A run that takes longer is not joined by another one, and one
// that fails is not repeated: the next one is near.
func marketplaceTask(pool *pgxpool.Pool, shops *connectors.Service, systemUserID int64, notifier marketplace.Notifier, logger *slog.Logger) (jobs.TaskHandler, jobs.CronRegistration) {
	worker := marketplace.NewWorker(pool, shops, sales.NewService(pool).Orders, app.NewSystemUserChecker(pool), systemUserID, notifier, logger)
	return jobs.TaskHandler{Type: jobs.TaskMarketplace, Handler: jobs.HandleMarketplace(worker.Run)},
		jobs.CronRegistration{Spec: "*/3 * * * *", Task: asynq.NewTask(jobs.TaskMarketplace, nil), Options: []asynq.Option{asynq.MaxRetry(0), asynq.Timeout(marketplace.Timeout), asynq.Unique(marketplace.Timeout)}}
}
