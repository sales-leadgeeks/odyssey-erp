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

// scheduleDue selects the schedules to send at $1. It compares whole UTC days,
// so that a scan starting a moment earlier than the last one does not push a
// report to the next hour. A monthly report goes out once in each calendar
// month, so that none is skipped after the 31st.
const scheduleDue = `is_active AND (last_sent_at IS NULL OR CASE frequency
	WHEN 'DAILY' THEN (last_sent_at AT TIME ZONE 'UTC')::date < ($1::timestamptz AT TIME ZONE 'UTC')::date
	WHEN 'WEEKLY' THEN (last_sent_at AT TIME ZONE 'UTC')::date <= ($1::timestamptz AT TIME ZONE 'UTC')::date - 7
	ELSE DATE_TRUNC('month', last_sent_at AT TIME ZONE 'UTC') < DATE_TRUNC('month', $1::timestamptz AT TIME ZONE 'UTC') END)`

type reportSchedule struct {
	ID                       int64
	Type                     string
	Recipients               []string
	DepartmentID, CostCenter pgtype.Int8
	PeriodOffset             int
}

func queueScheduledReports(ctx context.Context, db *pgxpool.Pool, client *asynq.Client, baseURL string, now time.Time) error {
	rows, err := db.Query(ctx, `SELECT id, report_type, recipients, department_id, cost_center_id, period_offset_months
		FROM report_schedules WHERE `+scheduleDue+` ORDER BY id`, now)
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
		// Marked and queued together: a failure to queue leaves the schedule due,
		// and of two scans running at once the second waits and finds it done.
		err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM report_schedules WHERE id = $1 FOR UPDATE`, schedule.ID); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE report_schedules SET last_sent_at = $1, updated_at = $1 WHERE id = $2 AND `+scheduleDue, now, schedule.ID)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO report_schedule_deliveries (schedule_id, status, detail) VALUES ($1, 'QUEUED', 'Email queued')`, schedule.ID); err != nil {
				return err
			}
			return enqueueScheduledReportEmail(ctx, client, task, schedule.ID, now)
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

// enqueueScheduledReportEmail gives one schedule one queue identity a day. A
// scan whose commit failed must not send twice, while a mail that failed for
// good, whose identity stays taken, must not silence the days after it.
func enqueueScheduledReportEmail(ctx context.Context, client *asynq.Client, task *asynq.Task, scheduleID int64, now time.Time) error {
	_, err := client.EnqueueContext(ctx, task,
		asynq.Queue(QueueDefault),
		asynq.MaxRetry(3),
		asynq.TaskID(fmt.Sprintf("report-schedule:%d:%s", scheduleID, now.Format("20060102"))),
	)
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}
