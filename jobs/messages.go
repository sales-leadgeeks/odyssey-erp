package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/hibiken/asynq"
)

// TaskMessages finds out what has become of messages to phones, and sends by email what did not arrive.
const TaskMessages = "messages:settle"

// HandleMessages returns the handler.
func HandleMessages(work func(context.Context) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return work(ctx) }
}

// EnqueueConnectorSweep has what waits for providers sent now, and not at the next minute.
func (c *Client) EnqueueConnectorSweep(ctx context.Context) error {
	_, err := c.client.EnqueueContext(ctx, asynq.NewTask(TaskConnectorOutboxSweep, nil), asynq.Queue(QueueDefault), asynq.MaxRetry(0), asynq.Unique(2*time.Second))
	if errors.Is(err, asynq.ErrDuplicateTask) {
		return nil
	}
	return err
}
