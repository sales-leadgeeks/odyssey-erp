package jobs

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const TypeReportScheduleScan = "reports:scan_schedules"

// HandleReportScheduleScanTask queues email delivery for schedules due at the scan time.
// baseURL is the address users open the application at; without it the mail
// says where to find the report instead of carrying a link that goes nowhere.
func HandleReportScheduleScanTask(logger *slog.Logger, db *pgxpool.Pool, client *asynq.Client, baseURL string) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, _ *asynq.Task) error {
		if err := queueScheduledReports(ctx, db, client, baseURL, time.Now().UTC()); err != nil {
			return err
		}
		logger.Info("processed report schedules")
		return nil
	}
}

type reportSchedule struct {
	ID                       int64
	Type                     string
	Recipients               []string
	DepartmentID, CostCenter pgtype.Int8
	PeriodOffset             int
}

func queueScheduledReports(ctx context.Context, db *pgxpool.Pool, client *asynq.Client, baseURL string, now time.Time) error {
	// Whole days, so that a scan starting a moment earlier than the last one
	// does not push a report to the next hour.
	rows, err := db.Query(ctx, `SELECT id, report_type, recipients, department_id, cost_center_id, period_offset_months
		FROM report_schedules WHERE is_active AND (last_sent_at IS NULL
			OR last_sent_at::date <= ($1::date - CASE frequency WHEN 'DAILY' THEN INTERVAL '1 day' WHEN 'WEEKLY' THEN INTERVAL '7 days' ELSE INTERVAL '1 month' END)::date)
		ORDER BY id`, now)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reportSchedule])
	if err != nil {
		return err
	}
	for _, schedule := range due {
		path, title := "/accounting/pnl", "Profit and Loss"
		if schedule.Type == "BUDGET_VS_ACTUAL" {
			path, title = "/accounting/budget", "Budget vs Actual"
		}
		period := now.AddDate(0, schedule.PeriodOffset, 0).Format("2006-01")
		url := fmt.Sprintf("%s?period=%s&department_id=%d&cost_center_id=%d", path, period, schedule.DepartmentID.Int64, schedule.CostCenter.Int64)
		task, err := NewEmailDeliveryTask(EmailDeliveryPayload{To: schedule.Recipients, Subject: fmt.Sprintf("%s — %s", title, period), BodyHTML: scheduledReportBody(baseURL, title, period, url)})
		if err != nil {
			return err
		}
		// Queued before it is marked sent: a crash in between repeats the
		// mail, which the queue identity catches, instead of losing it.
		if err := enqueueScheduledReportEmail(ctx, client, task, schedule.ID, period); err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE report_schedules SET last_sent_at = $1, updated_at = $1 WHERE id = $2`, now, schedule.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO report_schedule_deliveries (schedule_id, status, detail) VALUES ($1, 'QUEUED', 'Email queued')`, schedule.ID)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func scheduledReportBody(baseURL, title, period, path string) string {
	body := fmt.Sprintf("<p>Laporan %s untuk periode %s sudah siap. / Your scheduled %s report for %s is ready.</p>", title, period, title, period)
	if baseURL = strings.TrimRight(baseURL, "/"); baseURL == "" {
		return body + "<p>Buka menu Accounting di Odyssey ERP. / Open Accounting in Odyssey ERP.</p>"
	}
	return body + fmt.Sprintf(`<p><a href="%s">Buka laporan / Open report</a></p>`, html.EscapeString(baseURL+path))
}

// enqueueScheduledReportEmail gives one schedule/period one queue identity.
// Concurrent scanner ticks must not send the same report more than once while
// the first delivery is pending or being retried.
func enqueueScheduledReportEmail(ctx context.Context, client *asynq.Client, task *asynq.Task, scheduleID int64, period string) error {
	_, err := client.EnqueueContext(ctx, task,
		asynq.Queue(QueueDefault),
		asynq.MaxRetry(3),
		asynq.TaskID(fmt.Sprintf("report-schedule:%d:%s", scheduleID, period)),
	)
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}
