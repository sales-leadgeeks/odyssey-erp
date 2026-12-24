package jobs

import (
	"context"

	"github.com/hibiken/asynq"
)

// TaskRoleSync applies the roles in a company whose time has begun or is over.
const TaskRoleSync = "access:sync_roles"

// HandleRoleSync runs sync.
func HandleRoleSync(sync func(context.Context) error) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error { return sync(ctx) }
}
