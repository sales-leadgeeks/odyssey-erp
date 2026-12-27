package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
)

// TaskProductionPlanning plans the companies whose timetable says that it is time.
const TaskProductionPlanning = "mrp:planning"

// HandleProductionPlanning does so in the name of the system user.
func HandleProductionPlanning(logger *slog.Logger, planner *mrp.PlanningRunService, systemUser int64) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		news, err := planner.RunDue(ctx, time.Now(), systemUser)
		for _, n := range news {
			// People hear of it a few minutes later, see package duties.
			logger.Info("production was planned by its timetable", slog.Int64("company_id", n.CompanyID), slog.Int64("run_id", n.RunID), slog.Int("new_orders", n.Orders), slog.Int("new_findings", n.Findings))
		}
		return err
	}
}
