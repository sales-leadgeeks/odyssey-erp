package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
)

// Scheduled reports. The file has the name of what was here before, an export that nothing started: the documents of
// releases point to it.

const (
	// TaskReportsDue looks for reports whose time has come. The fixed mails of accounting have a scan of their own, see
	// report_schedule.go.
	TaskReportsDue = "reports:due"
	// TaskReportRun makes one report and gives it to the people who get it.
	TaskReportRun = "reports:run"
)

// ReportRunPayload names a run. What it is about is read from the database, with its company.
type ReportRunPayload struct {
	CompanyID int64 `json:"company_id"`
	RunID     int64 `json:"run_id"`
}

// TaskQueue is where tasks are put.
type TaskQueue interface {
	EnqueueContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

// EnqueueReportRun lets a worker make a report. A run can be in the queue twice: whoever comes second finds it taken. It is
// not tried again by the queue, but when the worker looks for what is due.
func EnqueueReportRun(ctx context.Context, queue TaskQueue, companyID, runID int64) error {
	payload, err := json.Marshal(ReportRunPayload{CompanyID: companyID, RunID: runID})
	if err != nil {
		return err
	}
	_, err = queue.EnqueueContext(ctx, asynq.NewTask(TaskReportRun, payload), asynq.Queue(QueueDefault), asynq.MaxRetry(0), asynq.Timeout(10*time.Minute))
	return err
}

// HandleReportsDue makes a run for every timetable whose time has come, once however many workers there are, and puts the
// runs that wait into the queue.
func HandleReportsDue(sender *reporting.Sender, queue TaskQueue) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		waiting, err := sender.Due(ctx, time.Now())
		for _, run := range waiting {
			err = errors.Join(err, EnqueueReportRun(ctx, queue, run.CompanyID, run.RunID))
		}
		return err
	}
}

// HandleReportRun makes and sends one report.
func HandleReportRun(logger *slog.Logger, sender *reporting.Sender) asynq.HandlerFunc {
	return func(ctx context.Context, task *asynq.Task) error {
		var p ReportRunPayload
		if err := json.Unmarshal(task.Payload(), &p); err != nil {
			return fmt.Errorf("report run: decode payload: %v: %w", err, asynq.SkipRetry)
		}
		if p.CompanyID <= 0 || p.RunID <= 0 {
			return fmt.Errorf("report run: company_id and run_id are required: %w", asynq.SkipRetry)
		}
		if err := sender.Run(ctx, p.CompanyID, p.RunID); err != nil {
			return fmt.Errorf("report run %d of company %d: %w: %w", p.RunID, p.CompanyID, err, asynq.SkipRetry)
		}
		logger.InfoContext(ctx, "report run", slog.Int64("company_id", p.CompanyID), slog.Int64("run_id", p.RunID))
		return nil
	}
}
