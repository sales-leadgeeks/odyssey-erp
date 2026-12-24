package jobs

import (
	"context"
	"log/slog"

	"github.com/hibiken/asynq"
)

// TaskApprovalReminders reminds approvers of steps that are overdue.
const TaskApprovalReminders = "approvals:remind_overdue"

// ApprovalEscalator is satisfied by approvals.Service.
type ApprovalEscalator interface {
	Escalate(ctx context.Context) (int, error)
}

// HandleApprovalReminders reminds each approver once a day while a step is overdue.
func HandleApprovalReminders(logger *slog.Logger, approvals ApprovalEscalator) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		reminded, err := approvals.Escalate(ctx)
		if err == nil && reminded > 0 {
			logger.Info("reminded approvers of overdue steps", slog.Int("count", reminded))
		}
		return err
	}
}
