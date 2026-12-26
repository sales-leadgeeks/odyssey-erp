package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/duties"
)

// TaskNoticesSoon tells people within minutes what has come to wait for them, TaskNoticesDaily every morning what is due.
const (
	TaskNoticesSoon  = "notices:soon"
	TaskNoticesDaily = "notices:daily"
)

// HandleNoticesSoon tells people what is new since the last time.
func HandleNoticesSoon(logger *slog.Logger, teller *duties.Teller) asynq.HandlerFunc {
	return told(logger, teller.TellSoon)
}

// HandleNoticesDaily tells people what is due or late today, once however often it runs.
func HandleNoticesDaily(logger *slog.Logger, teller *duties.Teller) asynq.HandlerFunc {
	return told(logger, func(ctx context.Context) (int, error) { return teller.TellDaily(ctx, time.Now()) })
}

func told(logger *slog.Logger, tell func(context.Context) (int, error)) asynq.HandlerFunc {
	return func(ctx context.Context, task *asynq.Task) error {
		sent, err := tell(ctx)
		if sent > 0 {
			logger.Info("people were told what waits for them", slog.String("task", task.Type()), slog.Int("notices", sent))
		}
		return err
	}
}
