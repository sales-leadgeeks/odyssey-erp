package jobs

import (
	"context"
	"errors"
	"log/slog"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
)

// TaskProductionDecisions closes decisions about production that nobody took in time, and removes those that are older
// than their policy keeps them. In the same night old runs of planning go, from which nothing was ordered.
const TaskProductionDecisions = "mrp:decisions"

// HandleProductionDecisions does so in the name of the system user.
func HandleProductionDecisions(logger *slog.Logger, decisions *mrp.DecisionService, planner *mrp.PlanningRunService, systemUser int64) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		removed, err := decisions.Tidy(ctx, systemUser)
		if removed > 0 {
			logger.Info("decisions about production were older than their policy keeps them", slog.Int64("removed", removed))
		}
		runs, failed := planner.RemoveOldRuns(ctx) // whatever became of the decisions
		if runs > 0 {
			logger.Info("old runs of planning were removed", slog.Int64("removed", runs))
		}
		return errors.Join(err, failed)
	}
}
