//go:build integration

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

// TestOutboxHoldClaimsWithoutHolds guards the Postgres claim query: an empty
// hold list must not turn `event_type = ANY(NULL)` into "claim nothing", and
// a held type must stay untouched.
//
// ProcessPending claims oldest-first across every event type, so running it on
// the shared test database would publish rows owned by other suites. The test
// therefore (a) only runs against a local server, (b) works in a scratch
// database created and dropped by the test itself, (c) uses its own unique
// event types and asserts by id.
func TestOutboxHoldClaimsWithoutHolds(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required for the outbox hold suite")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" {
		t.Skipf("outbox hold suite only runs against a local database, got host %q", h)
	}

	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	dbName := "outbox_hold_" + suffix

	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	_, err = admin.Exec(ctx, "CREATE DATABASE "+dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
	})

	scratch := *u
	scratch.Path = "/" + dbName
	applyAllMigrations(t, scratch.String())
	p, err := pgxpool.New(ctx, scratch.String())
	require.NoError(t, err)
	t.Cleanup(p.Close)

	var companyID int64
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO companies(code,name,base_currency) VALUES($1,'Outbox hold','IDR') RETURNING id`, "OBH-"+suffix).Scan(&companyID))

	repo := outbox.NewRepository(p)
	insert := func(eventType string) int64 {
		t.Helper()
		id, err := repo.InsertEvent(ctx, outbox.PublishRequest{
			CompanyID: companyID, CorrelationID: uuid.New(), EventType: eventType,
			AggregateType: "test", AggregateID: 1, Payload: map[string]string{"k": "v"},
		})
		require.NoError(t, err)
		return id
	}
	state := func(id int64) (published bool, attempts int, lastErr *string) {
		t.Helper()
		require.NoError(t, p.QueryRow(ctx, `SELECT published_at IS NOT NULL, publish_attempts, last_error FROM outbox_events WHERE id=$1`, id).Scan(&published, &attempts, &lastErr))
		return
	}

	plainType := "test.outbox_hold.plain." + suffix
	heldType := "test.outbox_hold.held." + suffix
	plainID := insert(plainType)
	heldID := insert(heldType)

	// No holds: the claim must still return and publish the event.
	var handled []int64
	d := outbox.NewDispatcher(p, repo, nil)
	d.Register(plainType, func(_ context.Context, e outbox.Event) error {
		handled = append(handled, e.ID)
		return nil
	})
	d.Register(heldType, func(_ context.Context, e outbox.Event) error {
		handled = append(handled, e.ID)
		return nil
	})
	// First pass holds heldType only: plain is published, held is untouched.
	d.Hold(heldType)
	require.NoError(t, d.ProcessPending(ctx, 100))
	require.Equal(t, []int64{plainID}, handled)
	published, attempts, lastErr := state(plainID)
	require.True(t, published)
	require.Equal(t, 1, attempts)
	require.Nil(t, lastErr)
	published, attempts, lastErr = state(heldID)
	require.False(t, published)
	require.Zero(t, attempts)
	require.Nil(t, lastErr)

	// Second dispatcher with no holds at all (nil hold list path): the
	// previously held event is now claimed and published.
	handled = nil
	d2 := outbox.NewDispatcher(p, repo, nil)
	d2.Register(heldType, func(_ context.Context, e outbox.Event) error {
		handled = append(handled, e.ID)
		return nil
	})
	require.NoError(t, d2.ProcessPending(ctx, 100))
	require.Equal(t, []int64{heldID}, handled)
	published, attempts, _ = state(heldID)
	require.True(t, published)
	require.Equal(t, 1, attempts)

	// A handler error wrapping outbox.ErrPermanent parks the event: its error
	// is recorded, publish_attempts jumps to the claim ceiling (10) and the
	// next pass does not claim it again.
	permanentType := "test.outbox_hold.permanent." + suffix
	permanentID := insert(permanentType)
	calls := 0
	d3 := outbox.NewDispatcher(p, repo, nil)
	d3.Register(permanentType, func(context.Context, outbox.Event) error {
		calls++
		return fmt.Errorf("invoice of another company: %w", outbox.ErrPermanent)
	})
	require.NoError(t, d3.ProcessPending(ctx, 100))
	require.NoError(t, d3.ProcessPending(ctx, 100))
	require.Equal(t, 1, calls, "a permanently failed event must not be claimed again")
	published, attempts, lastErr = state(permanentID)
	require.False(t, published)
	require.Equal(t, 10, attempts)
	require.NotNil(t, lastErr)
	require.Contains(t, *lastErr, "invoice of another company")

	// An event that is being handled is leased, and one that failed waits. A second worker
	// used to handle the first again, and ten sweeps used up all attempts of the other.
	slowType, failingType := "test.outbox_hold.slow."+suffix, "test.outbox_hold.failing."+suffix
	insert(slowType)
	failingID := insert(failingType)
	handled = nil
	second := outbox.NewDispatcher(p, repo, nil)
	second.Register(slowType, func(_ context.Context, e outbox.Event) error {
		handled = append(handled, e.ID)
		return nil
	})
	second.Hold(failingType)
	failures := 0
	first := outbox.NewDispatcher(p, repo, nil)
	first.Register(slowType, func(ctx context.Context, _ outbox.Event) error { return second.ProcessPending(ctx, 100) })
	first.Register(failingType, func(context.Context, outbox.Event) error {
		failures++
		return errors.New("try later")
	})
	for range 3 {
		require.NoError(t, first.ProcessPending(ctx, 100))
	}
	require.Empty(t, handled, "it was leased")
	require.Equal(t, 1, failures, "it waits")
	var wait float64
	require.NoError(t, p.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM next_attempt_at-NOW()) FROM outbox_events WHERE id=$1`, failingID).Scan(&wait))
	require.InDelta(t, 120, wait, 10)
}
