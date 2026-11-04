//go:build integration

package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
)

// The over-delivery suites (S8): open delivery orders (DRAFT, CONFIRMED,
// IN_TRANSIT) reserve the quantity of the sales order lines they name, and
// every delivery writer serializes on the sales order lines' row locks
// (LockSalesOrderLines) before it reads or changes what is reserved.

// overDeliverySetup creates, for company B of a fresh o2c fixture, a
// CONFIRMED one-line sales order for 5 of B's product with stock for it, and
// returns the stock-moving delivery service, the order and its line.
func overDeliverySetup(t *testing.T) (*pgxpool.Pool, o2cFixture, *deliveryorders.Service, int64, int64) {
	t.Helper()
	p, f := newO2CFixture(t)
	_, err := p.Exec(context.Background(), `INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3,100)`, f.B.WarehouseID, f.B.ProductID, deliveryStockTxStock)
	require.NoError(t, err)
	soID, lineIDs := f.createSalesOrder(t, p, f.B, o2cLine{ProductID: f.B.ProductID, Qty: 5, UnitPrice: 100})
	return p, f, newDeliveryStockTxService(p), soID, lineIDs[0]
}

func overDeliveryCreateRequest(f o2cFixture, soID, soLineID int64, qty float64) deliveryorders.CreateRequest {
	return deliveryorders.CreateRequest{
		CompanyID: f.B.ID, SalesOrderID: soID, WarehouseID: f.B.WarehouseID, DeliveryDate: f.B.DocDate,
		Lines: []deliveryorders.CreateLineReq{{SalesOrderLineID: soLineID, ProductID: f.B.ProductID, QuantityToDeliver: qty, LineOrder: 1}},
	}
}

// requireNoLockFailure fails when err carries SQLSTATE 40001
// (serialization_failure) or 40P01 (deadlock_detected): the guarded writers
// run at READ COMMITTED behind ordered row locks and must never see either.
func requireNoLockFailure(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		require.NotContains(t, []string{"40001", "40P01"}, pgErr.Code, "unexpected lock failure: %v", err)
	}
}

// salesOrderLineBlocker holds the sales order's line locks in its own
// transaction, so the writers started meanwhile queue on them in a known
// order; release lets them go.
type salesOrderLineBlocker struct {
	t  *testing.T
	p  *pgxpool.Pool
	tx pgx.Tx
}

func blockSalesOrderLines(t *testing.T, p *pgxpool.Pool, soID int64) *salesOrderLineBlocker {
	t.Helper()
	ctx := context.Background()
	tx, err := p.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT id FROM sales_order_lines WHERE sales_order_id = $1 ORDER BY id FOR UPDATE`, soID)
	require.NoError(t, err)
	b := &salesOrderLineBlocker{t: t, p: p, tx: tx}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return b
}

// waitForWaiters blocks until n backends wait on a lock inside the
// LockSalesOrderLines statement.
func (b *salesOrderLineBlocker) waitForWaiters(n int) {
	b.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		require.NoError(b.t, b.p.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%LockSalesOrderLines%'`).Scan(&waiting))
		if waiting >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatalf("timed out waiting for %d writers to queue on the sales order line locks", n)
}

func (b *salesOrderLineBlocker) release() {
	b.t.Helper()
	require.NoError(b.t, b.tx.Commit(context.Background()))
}

func overDeliveryLineQty(t *testing.T, p *pgxpool.Pool, doID int64) float64 {
	t.Helper()
	var qty float64
	require.NoError(t, p.QueryRow(context.Background(), `SELECT COALESCE(SUM(quantity_to_deliver),0)::float8 FROM delivery_order_lines WHERE delivery_order_id=$1`, doID).Scan(&qty))
	return qty
}

func overDeliveryStatus(t *testing.T, p *pgxpool.Pool, doID int64) string {
	t.Helper()
	var status string
	require.NoError(t, p.QueryRow(context.Background(), `SELECT status::text FROM delivery_orders WHERE id=$1`, doID).Scan(&status))
	return status
}

// TestDeliveryOverDeliveryTwoDrafts: a DRAFT delivery order for the whole
// remaining quantity reserves it, so a second one for the same line fails.
// Before the fix the check read sol.quantity - sol.quantity_delivered only,
// which drafts never move, and both drafts were created.
func TestDeliveryOverDeliveryTwoDrafts(t *testing.T) {
	_, f, svc, soID, soLineID := overDeliverySetup(t)
	ctx := context.Background()

	_, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
	require.NoError(t, err)
	_, err = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 1), f.B.UserID)
	require.ErrorIs(t, err, deliveryorders.ErrOverDelivery)
	require.ErrorContains(t, err, "remaining 0.00")
}

// TestDeliveryOverDeliveryCreateConfirmCreate: a CONFIRMED delivery order
// still reserves its quantity (quantity_delivered only moves on
// MarkDelivered), so creating another one for the same line fails.
func TestDeliveryOverDeliveryCreateConfirmCreate(t *testing.T) {
	_, f, svc, soID, soLineID := overDeliverySetup(t)
	ctx := context.Background()

	first, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
	require.NoError(t, err)
	_, err = svc.Confirm(ctx, first.ID, f.B.ID, f.B.UserID)
	require.NoError(t, err)
	_, err = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
	require.ErrorIs(t, err, deliveryorders.ErrOverDelivery)
}

// TestDeliveryOverDeliveryConcurrentCreate: two Create calls for the whole
// remaining quantity queue on the same sales order line lock; exactly one
// succeeds and the other sees the winner's reservation.
func TestDeliveryOverDeliveryConcurrentCreate(t *testing.T) {
	p, f, svc, soID, soLineID := overDeliverySetup(t)
	ctx := context.Background()

	blocker := blockSalesOrderLines(t, p, soID)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
		}(i)
	}
	blocker.waitForWaiters(2)
	blocker.release()
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		requireNoLockFailure(t, err)
		if err == nil {
			succeeded++
			continue
		}
		require.ErrorIs(t, err, deliveryorders.ErrOverDelivery)
	}
	require.Equal(t, 1, succeeded, "exactly one Create wins: %v", errs)

	var reserved float64
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(SUM(dol.quantity_to_deliver),0)::float8 FROM delivery_order_lines dol JOIN delivery_orders d ON d.id=dol.delivery_order_id WHERE dol.sales_order_line_id=$1 AND d.status <> 'CANCELLED'`, soLineID).Scan(&reserved))
	require.InDelta(t, 5, reserved, 1e-9)
}

// overDeliveryRace runs first and second against the same delivery order,
// queued on the sales order line locks in that order, and returns their
// errors. Neither may fail with 40001 or 40P01.
func overDeliveryRace(t *testing.T, p *pgxpool.Pool, soID int64, first, second func() error) (error, error) {
	t.Helper()
	blocker := blockSalesOrderLines(t, p, soID)
	var errFirst, errSecond error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errFirst = first() }()
	blocker.waitForWaiters(1)
	go func() { defer wg.Done(); errSecond = second() }()
	blocker.waitForWaiters(2)
	blocker.release()
	wg.Wait()
	requireNoLockFailure(t, errFirst)
	requireNoLockFailure(t, errSecond)
	return errFirst, errSecond
}

func overDeliveryUpdateLines(f o2cFixture, soLineID int64, qty float64) deliveryorders.UpdateRequest {
	lines := []deliveryorders.CreateLineReq{{SalesOrderLineID: soLineID, ProductID: f.B.ProductID, QuantityToDeliver: qty, LineOrder: 1}}
	return deliveryorders.UpdateRequest{Lines: &lines}
}

// TestDeliveryOverDeliveryUpdateVsConfirm: Update (lines 2 -> 3) and Confirm
// of the same DRAFT delivery order run concurrently. Confirm first: Update
// finds the order no longer DRAFT and fails with ErrStatusChanged before
// touching the lines, so the confirmed lines and the stock movement are the
// original 2. Update first: Confirm confirms the updated lines (3), read
// under its locks, not the 2 it saw before queueing.
func TestDeliveryOverDeliveryUpdateVsConfirm(t *testing.T) {
	t.Run("confirm first", func(t *testing.T) {
		p, f, svc, soID, soLineID := overDeliverySetup(t)
		ctx := context.Background()
		do, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 2), f.B.UserID)
		require.NoError(t, err)

		errConfirm, errUpdate := overDeliveryRace(t, p, soID,
			func() error { _, err := svc.Confirm(ctx, do.ID, f.B.ID, f.B.UserID); return err },
			func() error {
				_, err := svc.Update(ctx, do.ID, f.B.ID, overDeliveryUpdateLines(f, soLineID, 3))
				return err
			})
		require.NoError(t, errConfirm)
		require.ErrorIs(t, errUpdate, deliveryorders.ErrStatusChanged)
		require.Equal(t, "CONFIRMED", overDeliveryStatus(t, p, do.ID))
		require.InDelta(t, 2, overDeliveryLineQty(t, p, do.ID), 1e-9, "the lost Update must not replace the lines")
		require.InDelta(t, deliveryStockTxStock-2, deliveryStockTxQty(t, p, f.B.WarehouseID, f.B.ProductID), 1e-9)
	})

	t.Run("update first", func(t *testing.T) {
		p, f, svc, soID, soLineID := overDeliverySetup(t)
		ctx := context.Background()
		do, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 2), f.B.UserID)
		require.NoError(t, err)

		errUpdate, errConfirm := overDeliveryRace(t, p, soID,
			func() error {
				_, err := svc.Update(ctx, do.ID, f.B.ID, overDeliveryUpdateLines(f, soLineID, 3))
				return err
			},
			func() error { _, err := svc.Confirm(ctx, do.ID, f.B.ID, f.B.UserID); return err })
		require.NoError(t, errUpdate)
		require.NoError(t, errConfirm)
		require.Equal(t, "CONFIRMED", overDeliveryStatus(t, p, do.ID))
		require.InDelta(t, 3, overDeliveryLineQty(t, p, do.ID), 1e-9)
		require.InDelta(t, deliveryStockTxStock-3, deliveryStockTxQty(t, p, f.B.WarehouseID, f.B.ProductID), 1e-9,
			"Confirm must move the stock of the lines it confirmed")
	})

	t.Run("update over-delivers", func(t *testing.T) {
		// Another draft reserves 3 of the 5; raising this one from 2 to 3
		// would over-deliver, so Update fails and Confirm confirms the 2.
		p, f, svc, soID, soLineID := overDeliverySetup(t)
		ctx := context.Background()
		do, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 2), f.B.UserID)
		require.NoError(t, err)
		_, err = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 3), f.B.UserID)
		require.NoError(t, err)

		errUpdate, errConfirm := overDeliveryRace(t, p, soID,
			func() error {
				_, err := svc.Update(ctx, do.ID, f.B.ID, overDeliveryUpdateLines(f, soLineID, 3))
				return err
			},
			func() error { _, err := svc.Confirm(ctx, do.ID, f.B.ID, f.B.UserID); return err })
		require.ErrorIs(t, errUpdate, deliveryorders.ErrOverDelivery)
		require.NoError(t, errConfirm)
		require.InDelta(t, 2, overDeliveryLineQty(t, p, do.ID), 1e-9)
	})
}

// TestDeliveryOverDeliveryUpdateVsCancel: Update and Cancel of the same DRAFT
// delivery order run concurrently. Cancel first: Update fails with
// ErrStatusChanged and leaves the cancelled lines alone. Update first: the
// updated draft is then cancelled. Either way the cancelled order reserves
// nothing afterwards.
func TestDeliveryOverDeliveryUpdateVsCancel(t *testing.T) {
	cancel := deliveryorders.CancelRequest{Reason: "customer changed the order"}

	t.Run("cancel first", func(t *testing.T) {
		p, f, svc, soID, soLineID := overDeliverySetup(t)
		ctx := context.Background()
		do, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 2), f.B.UserID)
		require.NoError(t, err)
		cancel.CancelledBy = f.B.UserID

		errCancel, errUpdate := overDeliveryRace(t, p, soID,
			func() error { _, err := svc.Cancel(ctx, do.ID, f.B.ID, cancel); return err },
			func() error {
				_, err := svc.Update(ctx, do.ID, f.B.ID, overDeliveryUpdateLines(f, soLineID, 3))
				return err
			})
		require.NoError(t, errCancel)
		require.ErrorIs(t, errUpdate, deliveryorders.ErrStatusChanged)
		require.Equal(t, "CANCELLED", overDeliveryStatus(t, p, do.ID))
		require.InDelta(t, 2, overDeliveryLineQty(t, p, do.ID), 1e-9)

		_, err = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
		require.NoError(t, err, "a cancelled order reserves nothing")
	})

	t.Run("update first", func(t *testing.T) {
		p, f, svc, soID, soLineID := overDeliverySetup(t)
		ctx := context.Background()
		do, err := svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 2), f.B.UserID)
		require.NoError(t, err)
		cancel.CancelledBy = f.B.UserID

		errUpdate, errCancel := overDeliveryRace(t, p, soID,
			func() error {
				_, err := svc.Update(ctx, do.ID, f.B.ID, overDeliveryUpdateLines(f, soLineID, 3))
				return err
			},
			func() error { _, err := svc.Cancel(ctx, do.ID, f.B.ID, cancel); return err })
		require.NoError(t, errUpdate)
		require.NoError(t, errCancel)
		require.Equal(t, "CANCELLED", overDeliveryStatus(t, p, do.ID))
		require.InDelta(t, 3, overDeliveryLineQty(t, p, do.ID), 1e-9)

		_, err = svc.Create(ctx, overDeliveryCreateRequest(f, soID, soLineID, 5), f.B.UserID)
		require.NoError(t, err, "a cancelled order reserves nothing")
	})
}

// TestDeliveryOverDeliveryDuplicateLine: one request naming the same sales
// order line twice is refused before anything is written.
func TestDeliveryOverDeliveryDuplicateLine(t *testing.T) {
	p, f, svc, soID, soLineID := overDeliverySetup(t)
	req := overDeliveryCreateRequest(f, soID, soLineID, 2)
	req.Lines = append(req.Lines, deliveryorders.CreateLineReq{SalesOrderLineID: soLineID, ProductID: f.B.ProductID, QuantityToDeliver: 2, LineOrder: 2})
	_, err := svc.Create(context.Background(), req, f.B.UserID)
	require.ErrorIs(t, err, deliveryorders.ErrDuplicateLine)

	var n int
	require.NoError(t, p.QueryRow(context.Background(), `SELECT COUNT(*) FROM delivery_orders WHERE sales_order_id=$1`, soID).Scan(&n))
	require.Zero(t, n)
}
