package jobs

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Task names
const (
	TypeOverdueInvoicesScan = "invoices:scan_overdue"
)

// overdueBatch bounds one scan; what is left is picked up by the next.
const overdueBatch = 500

// overdueDue selects posted invoices with an open balance past their due date,
// of companies that send reminders, to customers with an address, that had no
// reminder within the company's interval.
const overdueDue = `
FROM ar_invoices i
JOIN v_ar_invoice_balance b ON b.id = i.id
JOIN customers c ON c.id = i.customer_id
JOIN companies co ON co.id = c.company_id
WHERE i.status = 'POSTED' AND b.balance > 0
  -- Whole days: due today is not overdue, and a scan that starts a moment
  -- earlier than the last one still counts as the next day.
  -- Dates are UTC whatever the session's time zone; a due date before 2000 is
  -- an old form's blank field.
  AND (i.due_at AT TIME ZONE 'UTC')::date < ($1::timestamptz AT TIME ZONE 'UTC')::date AND i.due_at >= '2000-01-01'
  AND co.ar_reminder_interval_days IS NOT NULL
  AND c.is_active AND TRIM(COALESCE(c.email, '')) <> ''
  AND (i.last_reminded_at IS NULL OR (i.last_reminded_at AT TIME ZONE 'UTC')::date <= ($1::timestamptz AT TIME ZONE 'UTC')::date - co.ar_reminder_interval_days)`

type overdueInvoice struct {
	ID       int64
	Number   string
	Balance  string
	Currency string
	DueAt    time.Time
	Email    string
	Customer string
	Company  string
}

// NewOverdueInvoicesScanTask creates a task to scan for overdue invoices.
func NewOverdueInvoicesScanTask() (*asynq.Task, error) {
	return asynq.NewTask(TypeOverdueInvoicesScan, nil), nil
}

// HandleOverdueInvoicesScanTask reminds customers of overdue AR invoices.
func HandleOverdueInvoicesScanTask(logger *slog.Logger, db *pgxpool.Pool, client *asynq.Client) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, _ *asynq.Task) error {
		return remindOverdueInvoices(ctx, logger, db, client, time.Now().UTC())
	}
}

func remindOverdueInvoices(ctx context.Context, logger *slog.Logger, db *pgxpool.Pool, client *asynq.Client, now time.Time) error {
	rows, err := db.Query(ctx, `SELECT i.id, i.number, ROUND(b.balance, 2)::text, i.currency, i.due_at, TRIM(c.email), c.name, co.name`+overdueDue+` ORDER BY i.id LIMIT $2`, now, overdueBatch)
	if err != nil {
		return fmt.Errorf("overdue invoices: %w", err)
	}
	due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[overdueInvoice])
	if err != nil {
		return fmt.Errorf("overdue invoices: %w", err)
	}
	queued := 0
	var failures []error
	for _, invoice := range due {
		sent, err := remindOne(ctx, db, client, invoice, now)
		if err != nil {
			failures = append(failures, fmt.Errorf("remind invoice %d: %w", invoice.ID, err))
			continue
		}
		if sent {
			queued++
		}
	}
	logger.Info("overdue invoices scan completed", slog.Int("reminders_queued", queued), slog.Int("failed", len(failures)))
	return errors.Join(failures...)
}

// remindOne marks the invoice and queues its email together: a failure to
// queue leaves it unmarked for the next scan, and of two scans running at once
// only one marks it.
func remindOne(ctx context.Context, db *pgxpool.Pool, client *asynq.Client, invoice overdueInvoice, now time.Time) (bool, error) {
	task, err := NewEmailDeliveryTask(EmailDeliveryPayload{
		To:      []string{invoice.Email},
		Subject: fmt.Sprintf("Pengingat pembayaran invoice %s / Payment reminder", invoice.Number),
		BodyHTML: fmt.Sprintf("<p>Yth. %s,</p><p>Invoice <strong>%s</strong> dari %s dengan sisa tagihan %s %s telah jatuh tempo pada %s. Abaikan pesan ini jika pembayaran sudah dilakukan.</p>"+
			"<p>Invoice <strong>%s</strong> from %s, with %s %s outstanding, was due on %s. Please ignore this message if you have already paid.</p>",
			html.EscapeString(invoice.Customer),
			html.EscapeString(invoice.Number), html.EscapeString(invoice.Company), html.EscapeString(invoice.Currency), invoice.Balance, invoice.DueAt.Format("02-01-2006"),
			html.EscapeString(invoice.Number), html.EscapeString(invoice.Company), html.EscapeString(invoice.Currency), invoice.Balance, invoice.DueAt.Format("2006-01-02")),
	})
	if err != nil {
		return false, err
	}
	sent := false
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// The lock comes first and alone: a scan that waited for it then checks
		// the invoice as the other one left it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM ar_invoices WHERE id = $1 FOR UPDATE`, invoice.ID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE ar_invoices SET last_reminded_at = $1 WHERE id = $2 AND id IN (SELECT i.id`+overdueDue+`)`, now, invoice.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = client.EnqueueContext(ctx, task, asynq.Queue(QueueDefault), asynq.MaxRetry(5),
			asynq.TaskID(fmt.Sprintf("ar-reminder-%d-%s", invoice.ID, now.Format("20060102"))))
		if errors.Is(err, asynq.ErrTaskIDConflict) {
			return nil // queued by a run whose commit failed; keep the mark
		}
		sent = err == nil
		return err
	})
	return sent, err
}
