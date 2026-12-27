package jobs

import (
	"context"

	"github.com/hibiken/asynq"
)

// TaskParcels asks carriers for what somebody has booked, and what has become of it.
const TaskParcels = "parcels:work"

// HandleParcels returns the handler.
func HandleParcels(work func(context.Context) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return work(ctx) }
}
