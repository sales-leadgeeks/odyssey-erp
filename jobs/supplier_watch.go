package jobs

import (
	"context"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TaskSupplierWatch looks after contracts with suppliers and their scorecards once a day (sourcing.Service.Watch).
const TaskSupplierWatch = "procurement:watch"

// HandleSupplierWatch says to watch which day it is where the companies work.
func HandleSupplierWatch(watch func(ctx context.Context, today time.Time) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return watch(ctx, shared.BusinessToday()) }
}
