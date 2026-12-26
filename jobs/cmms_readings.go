package jobs

import (
	"context"
	"log/slog"

	"github.com/hibiken/asynq"
)

// TaskCMMSOldReadings removes the readings of sensors that are older than their company wants to keep them.
const TaskCMMSOldReadings = "cmms:old_readings"

// HandleCMMSOldReadings runs once a night. What an attempt has removed stays removed when it fails later.
func HandleCMMSOldReadings(logger *slog.Logger, remove func(context.Context) (int64, error)) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		removed, err := remove(ctx)
		if removed > 0 {
			logger.Info("old readings of sensors removed", slog.Int64("readings", removed))
		}
		return err
	}
}
