//go:build integration

package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
)

// The return race suite (S9): CreateReturnDeliveryOrder sums what earlier
// returns take back inside its READ COMMITTED transaction, after locking the
// delivery order's lines (LockDeliveryOrderLines), so concurrent returns of
// the same delivery order run one after the other and the later one fails
// with ErrReturnExceedsDelivered instead of the raw P0001 of the trigger
// enforce_return_delivery_quantity.

// TestReturnRaceFullQuantity: two returns of the whole delivered quantity of
// the same delivery order are created concurrently through the service. A
// transaction holding the delivery order's line locks makes both queue
// before either can sum; on release exactly one succeeds, the other fails
// with ErrReturnExceedsDelivered (not a *pgconn.PgError, and never 40001 or
// 40P01), and the stored returned quantity never exceeds what was delivered.
func TestReturnRaceFullQuantity(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	soID, lineIDs := f.createSalesOrder(t, p, f.B, o2cLine{ProductID: f.B.ProductID, Qty: 5, UnitPrice: 100})
	doID := f.createDeliveryOrder(t, p, f.B, soID, map[int64]float64{lineIDs[0]: 5})
	f.deliverDeliveryOrder(t, f.B, doID)
	req := o2cFullReturnRequest(t, f.delivery, f.B, doID)
	require.Len(t, req.Lines, 1)
	require.InDelta(t, 5, req.Lines[0].QuantityReturned, 1e-9)

	blocker, err := p.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(ctx, `SELECT id FROM delivery_order_lines WHERE delivery_order_id = $1 ORDER BY id FOR UPDATE`, doID)
	require.NoError(t, err)

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(len(errs))
	for i := range errs {
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.delivery.CreateReturnDeliveryOrder(ctx, req, f.B.UserID)
		}(i)
	}
	returnRaceWaitForWaiters(t, p, blocker.Conn().PgConn().PID(), 2)
	require.NoError(t, blocker.Commit(ctx))
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			require.NotContains(t, []string{"40001", "40P01"}, pgErr.Code, "unexpected lock failure: %v", err)
			t.Fatalf("raw database error instead of a domain error: %v (SQLSTATE %s)", err, pgErr.Code)
		}
		if err == nil {
			succeeded++
			continue
		}
		require.ErrorIs(t, err, deliveryorders.ErrReturnExceedsDelivered)
	}
	require.Equal(t, 1, succeeded, "exactly one return wins: %v", errs)

	var returned, delivered float64
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(SUM(l.quantity_returned),0)::float8 FROM return_delivery_order_lines l
		JOIN return_delivery_orders r ON r.id = l.return_delivery_order_id
		WHERE r.original_delivery_order_id = $1 AND r.status <> 'CANCELLED'`, doID).Scan(&returned))
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(SUM(quantity_delivered),0)::float8 FROM delivery_order_lines WHERE delivery_order_id = $1`, doID).Scan(&delivered))
	require.InDelta(t, 5, delivered, 1e-9)
	require.InDelta(t, delivered, returned, 1e-9, "stored returned quantity must equal, never exceed, delivered")
	var returns int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM return_delivery_orders WHERE original_delivery_order_id = $1`, doID).Scan(&returns))
	require.Equal(t, 1, returns, "the losing return must not leave a header behind")
}

// returnRaceWaitForWaiters blocks until n backends other than the blocker
// wait on a lock while touching the delivery or return tables.
func returnRaceWaitForWaiters(t *testing.T, p *pgxpool.Pool, blockerPID uint32, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		require.NoError(t, p.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> $1 AND wait_event_type = 'Lock' AND query LIKE '%delivery_order%'`, int64(blockerPID)).Scan(&waiting))
		if waiting >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d return creators to queue on the delivery order line locks", n)
}
