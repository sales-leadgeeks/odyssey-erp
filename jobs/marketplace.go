package jobs

import (
	"context"

	"github.com/hibiken/asynq"
)

// TaskMarketplace takes over orders of shops, and tells the shops what was shipped and what can still be sold.
const TaskMarketplace = "marketplace:work"

// HandleMarketplace returns the handler.
func HandleMarketplace(work func(context.Context) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return work(ctx) }
}
