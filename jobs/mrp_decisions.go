package jobs

import (
	"context"
	"log/slog"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
)

// TaskProductionDecisions closes decisions about production that nobody took in time, and removes those that are older
// than their policy keeps them.
const TaskProductionDecisions = "mrp:decisions"

// HandleProductionDecisions does so in the name of the system user.
func HandleProductionDecisions(logger *slog.Logger, decisions *mrp.DecisionService, systemUser int64) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		removed, err := decisions.Tidy(ctx, systemUser)
		if removed > 0 {
			logger.Info("decisions about production were older than their policy keeps them", slog.Int64("removed", removed))
		}
		return err
	}
}
