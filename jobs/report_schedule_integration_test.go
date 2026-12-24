//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestScheduledReportsAreQueuedOncePerInterval(t *testing.T) {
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
	mark := fmt.Sprint(time.Now().UnixNano())
	schedule := func(kind, frequency string, active bool) {
		_, err := pool.Exec(ctx, `INSERT INTO report_schedules(report_type,recipients,frequency,is_active) VALUES($1,$2,$3,$4)`, kind, []string{frequency + mark + "@example.test"}, frequency, active)
		require.NoError(t, err)
	}
	schedule("PNL", "DAILY", true)
	schedule("BUDGET_VS_ACTUAL", "WEEKLY", true)
	schedule("PNL", "MONTHLY", false)

	// Each scan gets its own queue: here only the schedule decides, not the
	// identity that stops duplicates of a mail still waiting.
	scan := func(at time.Time) (sent []EmailDeliveryPayload) {
		redis := asynq.RedisClientOpt{Addr: miniredis.RunT(t).Addr()}
		client, inspector := asynq.NewClient(redis), asynq.NewInspector(redis)
		defer func() { _ = client.Close(); _ = inspector.Close() }()
		require.NoError(t, queueScheduledReports(ctx, pool, client, "https://erp.example.test/", at))
		tasks, err := inspector.ListPendingTasks(QueueDefault)
		if err != nil {
			return nil // nothing was queued, so the queue does not exist
		}
		for _, task := range tasks {
			var mail EmailDeliveryPayload
			require.NoError(t, json.Unmarshal(task.Payload, &mail))
			if strings.Contains(mail.To[0], mark) {
				sent = append(sent, mail)
			}
		}
		return sent
	}
	day := time.Date(2026, 3, 10, 0, 5, 0, 0, time.UTC)
	require.Len(t, scan(day), 2, "the inactive one stays quiet")
	require.Empty(t, scan(day.Add(time.Hour)))
	daily := scan(day.AddDate(0, 0, 1).Add(-30 * time.Millisecond))
	require.Len(t, daily, 1)
	require.Contains(t, daily[0].BodyHTML, `href="https://erp.example.test/accounting/pnl?period=2026-03`)
	require.Len(t, scan(day.AddDate(0, 0, 7)), 2)
	// Two scans at once, with queues that do not know of each other.
	later := day.AddDate(0, 0, 14)
	var wg sync.WaitGroup
	var overlapping atomic.Int64
	for range 2 {
		wg.Go(func() { overlapping.Add(int64(len(scan(later)))) })
	}
	wg.Wait()
	require.EqualValues(t, 2, overlapping.Load())
	var deliveries int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM report_schedule_deliveries d JOIN report_schedules s ON s.id=d.schedule_id WHERE s.recipients[1] LIKE $1`, "%"+mark+"%").Scan(&deliveries))
	require.Equal(t, 7, deliveries)
	require.NotContains(t, scheduledReportBody("", "x", "2026-03", "/accounting/pnl"), "href", "no link without an address")
}

func TestAFailedReportMailDoesNotSilenceTheNextDays(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	mark := fmt.Sprint(time.Now().UnixNano())
	for _, frequency := range []string{"DAILY", "MONTHLY"} {
		_, err := pool.Exec(ctx, `INSERT INTO report_schedules(report_type,recipients,frequency) VALUES('PNL',$1,$2)`, []string{frequency + mark + "@example.test"}, frequency)
		require.NoError(t, err)
	}
	redis := asynq.RedisClientOpt{Addr: miniredis.RunT(t).Addr()}
	client, inspector := asynq.NewClient(redis), asynq.NewInspector(redis)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
	// scan returns the frequencies queued, and fails their mails for good.
	scan := func(at time.Time) (sent []string) {
		require.NoError(t, queueScheduledReports(ctx, pool, client, "", at))
		tasks, err := inspector.ListPendingTasks(QueueDefault)
		require.NoError(t, err)
		for _, task := range tasks {
			var mail EmailDeliveryPayload
			require.NoError(t, json.Unmarshal(task.Payload, &mail))
			if frequency, ours := strings.CutSuffix(mail.To[0], mark+"@example.test"); ours {
				sent = append(sent, frequency)
			}
			require.NoError(t, inspector.ArchiveTask(QueueDefault, task.ID))
		}
		sort.Strings(sent)
		return sent
	}
	require.Equal(t, []string{"DAILY", "MONTHLY"}, scan(time.Date(2026, 1, 31, 0, 5, 0, 0, time.UTC)))
	require.Equal(t, []string{"DAILY", "MONTHLY"}, scan(time.Date(2026, 2, 1, 0, 5, 0, 0, time.UTC)), "February is not skipped")
	require.Equal(t, []string{"DAILY"}, scan(time.Date(2026, 2, 2, 0, 5, 0, 0, time.UTC)))
}
