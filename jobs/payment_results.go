package jobs

import (
	"context"

	"github.com/hibiken/asynq"
)

// TaskPaymentResults asks payment providers what has become of payments to suppliers, and books it.
const TaskPaymentResults = "finance:payment_results"

// HandlePaymentResults returns the handler.
func HandlePaymentResults(look func(context.Context) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return look(ctx) }
}
