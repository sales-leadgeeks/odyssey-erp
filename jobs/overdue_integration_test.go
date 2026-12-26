//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestOverdueRemindersFollowTheCompanyInterval(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(os.Getenv("PG_DSN"))
	require.NoError(t, err)
	config.ConnConfig.RuntimeParams["timezone"] = "America/New_York" // must not matter
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	redis := asynq.RedisClientOpt{Addr: miniredis.RunT(t).Addr()}
	client, inspector := asynq.NewClient(redis), asynq.NewInspector(redis)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
	suffix := fmt.Sprint(time.Now().UnixNano())
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, pool.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "remind-"+suffix+"@example.test")
	invoice := func(name string, interval any, email string, dueDays int, total, credited float64) int64 {
		company := id(`INSERT INTO companies(code,name,ar_reminder_interval_days) VALUES($1,'Co <b>',$2) RETURNING id`, name+suffix, interval)
		customer := id(`INSERT INTO customers(code,name,company_id,created_by,email) VALUES($1,'Cust <i>',$2,$3,$4) RETURNING id`, name+suffix, company, user, email)
		inv := id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,$3,'POSTED',(NOW() AT TIME ZONE 'Asia/Jakarta')::date+$4::int) RETURNING id`, name+"-"+suffix, customer, total, dueDays)
		if credited > 0 {
			payment := id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method) VALUES($1,$2,$3,NOW(),'BANK') RETURNING id`, "PAY-"+name+suffix, inv, credited)
			_, err := pool.Exec(ctx, `INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,$3)`, payment, inv, credited)
			require.NoError(t, err)
		}
		return inv
	}
	due := invoice("DUE", 7, " due@example.test ", -3, 100, 40)
	invoice("OFF", nil, "off@example.test", -3, 100, 0)
	invoice("LATER", 7, "later@example.test", 60, 100, 0)
	invoice("TODAY", 7, "today@example.test", 0, 100, 0)
	blank := invoice("BLANK", 7, "blank@example.test", -3, 100, 0)
	_, err = pool.Exec(ctx, `UPDATE ar_invoices SET due_at='0001-01-01' WHERE id=$1`, blank)
	require.NoError(t, err)
	invoice("PAID", 7, "paid@example.test", -3, 100, 100)
	invoice("NOADDRESS", 7, "", -3, 100, 0)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	queued := func() (out []EmailDeliveryPayload) {
		tasks, err := inspector.ListPendingTasks(QueueDefault)
		if err != nil {
			return nil
		}
		for _, task := range tasks {
			var payload EmailDeliveryPayload
			require.NoError(t, json.Unmarshal(task.Payload, &payload))
			out = append(out, payload)
		}
		return out
	}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(8 * time.Hour) // the scan runs at 08:00
	var wg sync.WaitGroup
	for range 4 { // scans at the same moment send one reminder
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = remindOverdueInvoices(ctx, logger, pool, client, now)
		}()
	}
	wg.Wait()
	mails := queued()
	require.Len(t, mails, 1)
	require.Equal(t, []string{"due@example.test"}, mails[0].To)
	require.Contains(t, mails[0].BodyHTML, "IDR 60.00", "the open balance, not the total")
	require.Contains(t, mails[0].BodyHTML, "Cust &lt;i&gt;")
	require.NotContains(t, mails[0].BodyHTML, "<b>")

	_, err = pool.Exec(ctx, `UPDATE ar_invoices SET due_at=NOW()+INTERVAL '90 days' WHERE number=$1`, "TODAY-"+suffix)
	require.NoError(t, err)
	require.NoError(t, remindOverdueInvoices(ctx, logger, pool, client, now.AddDate(0, 0, 6)))
	require.Len(t, queued(), 1, "still within the interval")
	require.NoError(t, remindOverdueInvoices(ctx, logger, pool, client, now.AddDate(0, 0, 7).Add(-40*time.Millisecond)))
	require.Len(t, queued(), 2, "a scan that starts a moment earlier than the last still counts as the day")

	// A queue that is down leaves the invoice unmarked, so it is retried.
	broken := asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = broken.Close() })
	before := id(`SELECT EXTRACT(EPOCH FROM last_reminded_at)::bigint FROM ar_invoices WHERE id=$1`, due)
	require.Error(t, remindOverdueInvoices(ctx, logger, pool, broken, now.AddDate(0, 0, 20)))
	require.Equal(t, before, id(`SELECT EXTRACT(EPOCH FROM last_reminded_at)::bigint FROM ar_invoices WHERE id=$1`, due))
}
