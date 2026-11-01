//go:build integration

package e2e

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
)

// The AR payment race suite (S13): RegisterARPayment and PostARCreditNote
// run at READ COMMITTED, lock the invoices they apply to
// (Repository.LockInvoicesForUpdate, ids sorted) and only then read the
// balance (total - payment allocations - credit-note allocations), so a
// writer that queued behind another sees what that one committed.

// arInvoiceBlocker holds an invoice's row lock in its own transaction, so the
// writers started meanwhile queue on it in a known order.
type arInvoiceBlocker struct {
	t  *testing.T
	p  *pgxpool.Pool
	tx pgx.Tx
}

func blockARInvoice(t *testing.T, p *pgxpool.Pool, invoiceID int64) *arInvoiceBlocker {
	t.Helper()
	ctx := context.Background()
	tx, err := p.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SELECT id FROM ar_invoices WHERE id = $1 FOR UPDATE`, invoiceID)
	require.NoError(t, err)
	return &arInvoiceBlocker{t: t, p: p, tx: tx}
}

// waitForWaiters blocks until n backends other than the blocker wait on a
// lock in a statement touching the AR invoice tables.
func (b *arInvoiceBlocker) waitForWaiters(n int) {
	b.t.Helper()
	pid := int64(b.tx.Conn().PgConn().PID())
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		require.NoError(b.t, b.p.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> $1 AND wait_event_type = 'Lock' AND query LIKE '%ar_invoice%'`, pid).Scan(&waiting))
		if waiting >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatalf("timed out waiting for %d AR writers to queue on the invoice lock", n)
}

func (b *arInvoiceBlocker) release() {
	b.t.Helper()
	require.NoError(b.t, b.tx.Commit(context.Background()))
}

func arRaceAllocated(t *testing.T, p *pgxpool.Pool, invoiceID int64) (payments, credits float64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0)::float8 FROM ar_payment_allocations WHERE ar_invoice_id=$1`, invoiceID).Scan(&payments))
	require.NoError(t, p.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0)::float8 FROM ar_credit_note_allocations WHERE ar_invoice_id=$1`, invoiceID).Scan(&credits))
	return payments, credits
}

func arRacePayment(f o2cFixture, c o2cCompany, invoiceID int64, number string, amount float64) error {
	_, err := f.ar.RegisterARPayment(context.Background(), c.ID, ar.CreateARPaymentInput{
		Number: number, Currency: "IDR", Amount: amount, PaidAt: time.Now(), Method: "BANK", CreatedBy: c.UserID,
		Allocations: []ar.PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: amount}},
	})
	return err
}

// TestARPaymentRaceFullBalance: two payments of an invoice's whole balance
// are registered concurrently while a transaction holds the invoice's lock.
// On release exactly one is written; the other fails with
// ErrInsufficientAmount (never 40001 or 40P01) and allocations never exceed
// the total. Before the fix both passed the pool-read balance check and both
// were allocated.
func TestARPaymentRaceFullBalance(t *testing.T) {
	p, f := newO2CFixture(t)
	c := f.A
	invoiceID := f.createARInvoice(t, c, c.CustomerID, 300)

	blocker := blockARInvoice(t, p, invoiceID)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(len(errs))
	for i := range errs {
		go func(i int) {
			defer wg.Done()
			errs[i] = arRacePayment(f, c, invoiceID, "ARRACE-"+f.RC11.Suffix+"-"+strconv.Itoa(i), 300)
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
		require.ErrorIs(t, err, ar.ErrInsufficientAmount)
	}
	require.Equal(t, 1, succeeded, "exactly one payment wins: %v", errs)

	paid, credited := arRaceAllocated(t, p, invoiceID)
	require.Zero(t, credited)
	require.LessOrEqual(t, paid, 300.0, "allocations must not exceed the invoice total")
	require.InDelta(t, 300, paid, 1e-9)
	var payments int
	require.NoError(t, p.QueryRow(context.Background(), `SELECT COUNT(*) FROM ar_payments WHERE number LIKE $1`, "ARRACE-"+f.RC11.Suffix+"-%").Scan(&payments))
	require.Equal(t, 1, payments, "the losing payment must not leave a header behind")
}

// TestARPaymentRaceCreditNote: a payment of 200 and the posting of a credit
// note of 150 on an invoice of 300 queue on the invoice's lock, payment
// first. The payment is written; the credit note then exceeds the remaining
// 100 and fails with ErrCreditExceedsBalance, stays DRAFT and is not
// allocated. Before the fix the credit-note check ignored payments and both
// applied (350 against 300).
func TestARPaymentRaceCreditNote(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	c := f.A
	invoiceID := f.createARInvoice(t, c, c.CustomerID, 300)
	note, err := ar.NewRepository(p).CreateARCreditNote(ctx, ar.CreateARCreditNoteInput{
		CustomerID: c.CustomerID, ARInvoiceID: invoiceID, Number: "ARRACE-CN-" + f.RC11.Suffix,
		Currency: "IDR", Reason: "race", CreatedBy: c.UserID,
		Lines: []ar.CreateARCreditNoteLineInput{{ProductID: c.ProductID, Description: "x", Quantity: 1, UnitPrice: 150}},
	})
	require.NoError(t, err)

	blocker := blockARInvoice(t, p, invoiceID)
	var payErr, noteErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		payErr = arRacePayment(f, c, invoiceID, "ARRACE-P-"+f.RC11.Suffix, 200)
	}()
	blocker.waitForWaiters(1)
	go func() {
		defer wg.Done()
		noteErr = f.ar.PostARCreditNote(ctx, c.ID, ar.PostARCreditNoteInput{CreditNoteID: note.ID, PostedBy: c.UserID})
	}()
	blocker.waitForWaiters(2)
	blocker.release()
	wg.Wait()

	requireNoLockFailure(t, payErr)
	requireNoLockFailure(t, noteErr)
	require.NoError(t, payErr)
	require.ErrorIs(t, noteErr, ar.ErrCreditExceedsBalance)
	var pgErr *pgconn.PgError
	require.False(t, errors.As(noteErr, &pgErr), "domain error expected, got %v", noteErr)

	paid, credited := arRaceAllocated(t, p, invoiceID)
	require.InDelta(t, 200, paid, 1e-9)
	require.Zero(t, credited, "the refused credit note must not be allocated")
	var status string
	require.NoError(t, p.QueryRow(ctx, `SELECT status FROM ar_credit_notes WHERE id=$1`, note.ID).Scan(&status))
	require.Equal(t, "DRAFT", status)
}
