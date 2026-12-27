package main

import (
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/parcels"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// wireParcels has carriers asked under the profile that has pages for it. Elsewhere their notices are held.
func wireParcels(news *outbox.Dispatcher, profile app.ReleaseProfile, pool *pgxpool.Pool, carriers *connectors.Service, systemUserID int64, logger *slog.Logger) *parcels.Worker {
	if profile != app.ReleaseProfileFull {
		news.Hold(connectors.ParcelsMoved)
		return nil
	}
	worker := parcels.NewWorker(pool, carriers, parcelLoads(pool), systemUserID, logger)
	worker.Register(news)
	return worker
}

// parcelLoads records what has become of deliveries. That moves no stock and posts nothing: transfers, which do, are received
// by people.
func parcelLoads(pool *pgxpool.Pool) *distribution.Loads {
	return distribution.NewLoads(pool, distribution.NewTransfers(pool, nil, nil), app.LoadDeliveries{Orders: deliveryorders.NewService(deliveryorders.NewRepository(pool))}, app.LoadTrips{Transport: logistics.NewTransport(pool)})
}

// parcelsTask asks the carriers every minute. A run that takes longer is not joined by another one, and one that fails is not
// repeated: the next one is near.
func parcelsTask(worker *parcels.Worker) (jobs.TaskHandler, jobs.CronRegistration) {
	return jobs.TaskHandler{Type: jobs.TaskParcels, Handler: jobs.HandleParcels(worker.Run)},
		jobs.CronRegistration{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskParcels, nil), Options: []asynq.Option{asynq.MaxRetry(0), asynq.Timeout(parcels.Timeout), asynq.Unique(parcels.Timeout)}}
}
