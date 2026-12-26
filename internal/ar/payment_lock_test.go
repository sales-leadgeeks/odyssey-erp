package ar

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// postedInvoice creates and posts a total-only invoice through the service.
func postedInvoice(t *testing.T, svc *Service, number string, total float64) int64 {
	t.Helper()
	ctx := context.Background()
	inv, err := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: number, Total: total, CreatedBy: 1})
	require.NoError(t, err)
	require.NoError(t, svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 1}))
	return inv.ID
}

// TestRegisterARPaymentSumsAllocationsPerInvoice: two allocations of 60 to
// one invoice of 100 in one payment are 120 against that invoice, which
// exceeds its balance even though each allocation alone fits.
func TestRegisterARPaymentSumsAllocationsPerInvoice(t *testing.T) {
	repo := newMemoryARRepo()
	svc := NewService(repo)
	invoiceID := postedInvoice(t, svc, "INV-SUM", 100)

	_, err := svc.RegisterARPayment(context.Background(), testCompanyID, CreateARPaymentInput{
		Number: "PAY-SUM", Amount: 120, CreatedBy: 2,
		Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 60}, {ARInvoiceID: invoiceID, Amount: 60}},
	})
	require.ErrorIs(t, err, ErrInsufficientAmount)
	require.Empty(t, repo.payments, "a refused payment must not be written")
}

// lockLedger is one in-memory ledger behind both the payment transaction
// (TxRepository) and the credit-note posting transaction (creditNotePostTx):
// balances subtract payment and credit-note allocations alike. calls records
// the order of the transactional steps.
type lockLedger struct {
	*memoryARRepo
	credits map[int64]float64
	// lockStatus, when set for an invoice, is the status the lock reads
	// (the row changed after the service's pre-transaction read).
	lockStatus map[int64]ARInvoiceStatus
	calls      []string
	isolation  []pgx.TxIsoLevel
}

func newLockLedger() *lockLedger {
	return &lockLedger{memoryARRepo: newMemoryARRepo(), credits: map[int64]float64{}, lockStatus: map[int64]ARInvoiceStatus{}}
}

func (l *lockLedger) WithTxIsolation(ctx context.Context, iso pgx.TxIsoLevel, fn func(context.Context, TxRepository) error) error {
	l.isolation = append(l.isolation, iso)
	return fn(ctx, l)
}

func (l *lockLedger) LockInvoicesForUpdate(_ context.Context, ids []int64) ([]LockedInvoice, error) {
	l.calls = append(l.calls, fmt.Sprintf("lock%v", ids))
	out := make([]LockedInvoice, 0, len(ids))
	for _, id := range ids {
		inv, ok := l.invoices[id]
		if !ok {
			continue
		}
		status := inv.Status
		if s, ok := l.lockStatus[id]; ok {
			status = s
		}
		out = append(out, LockedInvoice{ID: id, Status: status, Total: inv.Total, Currency: inv.Currency})
	}
	return out, nil
}

func (l *lockLedger) InvoiceBalancesTx(ctx context.Context, ids []int64) (map[int64]float64, error) {
	l.calls = append(l.calls, fmt.Sprintf("balances%v", ids))
	out := make(map[int64]float64, len(ids))
	for _, id := range ids {
		_, _, balance, err := l.GetInvoiceBalance(ctx, testCompanyID, id)
		if err != nil {
			return nil, err
		}
		out[id] = balance - l.credits[id]
	}
	return out, nil
}

func (l *lockLedger) CreateARPayment(ctx context.Context, input CreateARPaymentInput) (*ARPayment, error) {
	l.calls = append(l.calls, "insert-payment")
	return l.memoryARRepo.CreateARPayment(ctx, input)
}

func (l *lockLedger) CreatePaymentAllocation(ctx context.Context, paymentID, invoiceID int64, amount float64) error {
	l.calls = append(l.calls, fmt.Sprintf("insert-allocation:%d", invoiceID))
	return l.memoryARRepo.CreatePaymentAllocation(ctx, paymentID, invoiceID, amount)
}

func (l *lockLedger) markCreditNotePosted(_ context.Context, id, _ int64) (bool, error) {
	l.calls = append(l.calls, fmt.Sprintf("post-credit-note:%d", id))
	return true, nil
}

func (l *lockLedger) insertCreditNoteAllocation(_ context.Context, _, invoiceID int64, amount float64) error {
	l.calls = append(l.calls, fmt.Sprintf("insert-credit-allocation:%d", invoiceID))
	l.credits[invoiceID] += amount
	return nil
}

// TestRegisterARPaymentLocksBeforeBalanceBeforeInsert: the payment
// transaction runs at READ COMMITTED and locks every allocated invoice
// (sorted ids), then reads the balances, then writes.
func TestRegisterARPaymentLocksBeforeBalanceBeforeInsert(t *testing.T) {
	l := newLockLedger()
	svc := NewService(l)
	first := postedInvoice(t, svc, "INV-L1", 100)
	second := postedInvoice(t, svc, "INV-L2", 100)
	l.isolation, l.calls = nil, nil

	_, err := svc.RegisterARPayment(context.Background(), testCompanyID, CreateARPaymentInput{
		Number: "PAY-L", Amount: 150, CreatedBy: 2,
		Allocations: []PaymentAllocationInput{{ARInvoiceID: second, Amount: 50}, {ARInvoiceID: first, Amount: 100}},
	})
	require.NoError(t, err)
	require.Equal(t, []pgx.TxIsoLevel{pgx.ReadCommitted}, l.isolation)
	ids := fmt.Sprintf("%v", []int64{first, second})
	require.Equal(t, []string{
		"lock" + ids, "balances" + ids, "insert-payment",
		fmt.Sprintf("insert-allocation:%d", second), fmt.Sprintf("insert-allocation:%d", first),
	}, l.calls)
}

// TestRegisterARPaymentChecksLockedStatusBeforeBalance: an invoice voided
// after the service's first read is refused with ErrInvalidStatus from the
// locked row, even though the allocation also exceeds its balance, and
// nothing is written.
func TestRegisterARPaymentChecksLockedStatusBeforeBalance(t *testing.T) {
	l := newLockLedger()
	svc := NewService(l)
	invoiceID := postedInvoice(t, svc, "INV-V", 100)
	l.lockStatus[invoiceID] = ARStatusVoid

	_, err := svc.RegisterARPayment(context.Background(), testCompanyID, CreateARPaymentInput{
		Number: "PAY-V", Amount: 500, CreatedBy: 2,
		Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 500}},
	})
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.NotContains(t, l.calls, "insert-payment")
	require.Empty(t, l.payments)
}

// TestPaymentThenCreditNoteExceedingTotal: after a payment of 70 on an
// invoice of 100, a credit note of 40 is refused with ErrCreditExceedsBalance
// (payments count against what a credit note may apply) and is not
// allocated; one of 30 fits.
func TestPaymentThenCreditNoteExceedingTotal(t *testing.T) {
	ctx := context.Background()
	l := newLockLedger()
	svc := NewService(l)
	invoiceID := postedInvoice(t, svc, "INV-PC", 100)
	_, err := svc.RegisterARPayment(ctx, testCompanyID, CreateARPaymentInput{
		Number: "PAY-PC", Amount: 70, CreatedBy: 2, Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 70}},
	})
	require.NoError(t, err)

	l.calls = nil
	require.ErrorIs(t, postCreditNoteTx(ctx, l, 9, invoiceID, 4, 40, nil), ErrCreditExceedsBalance)
	ids := fmt.Sprintf("%v", []int64{invoiceID})
	require.Equal(t, []string{"lock" + ids, "balances" + ids}, l.calls, "a refused credit note must not be posted or allocated")
	require.Zero(t, l.credits[invoiceID])

	require.NoError(t, postCreditNoteTx(ctx, l, 9, invoiceID, 4, 30, nil))
	require.InDelta(t, 30, l.credits[invoiceID], 1e-9)
}

// TestCreditNoteThenPaymentExceedingTotal: after a credit note of 40 on an
// invoice of 100, a payment of 70 is refused with ErrInsufficientAmount
// (credit notes count against the payable balance); one of 60 fits.
func TestCreditNoteThenPaymentExceedingTotal(t *testing.T) {
	ctx := context.Background()
	l := newLockLedger()
	svc := NewService(l)
	invoiceID := postedInvoice(t, svc, "INV-CP", 100)
	require.NoError(t, postCreditNoteTx(ctx, l, 9, invoiceID, 4, 40, nil))

	_, err := svc.RegisterARPayment(ctx, testCompanyID, CreateARPaymentInput{
		Number: "PAY-CP", Amount: 70, CreatedBy: 2, Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 70}},
	})
	require.ErrorIs(t, err, ErrInsufficientAmount)
	require.Empty(t, l.payments)

	_, err = svc.RegisterARPayment(ctx, testCompanyID, CreateARPaymentInput{
		Number: "PAY-CP2", Amount: 60, CreatedBy: 2, Allocations: []PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 60}},
	})
	require.NoError(t, err)
}

// createNoteTx is the credit-note creation transaction: the return row lock
// reports status, existing reports a live credit note for the return.
type createNoteTx struct {
	status   string
	existing bool
	calls    []string
}

func (c *createNoteTx) lockReturnStatus(_ context.Context, returnID int64) (string, error) {
	c.calls = append(c.calls, fmt.Sprintf("lock-return:%d", returnID))
	return c.status, nil
}

func (c *createNoteTx) liveCreditNoteExists(_ context.Context, returnID int64) (bool, error) {
	c.calls = append(c.calls, fmt.Sprintf("exists:%d", returnID))
	return c.existing, nil
}

func (c *createNoteTx) leftToCredit(context.Context, int64) (map[int64]creditedLine, error) {
	return map[int64]creditedLine{}, nil
}

func (c *createNoteTx) insertCreditNote(_ context.Context, note *ARCreditNote, _ []creditedLine) error {
	c.calls = append(c.calls, "insert")
	note.ID = 77
	return nil
}

func creditNoteInputForReturn(returnID int64) CreateARCreditNoteInput {
	return CreateARCreditNoteInput{
		CustomerID: 100, ARInvoiceID: 1, ReturnDeliveryOrderID: returnID, Number: "CN-1", Currency: "IDR", CreatedBy: 2,
		Lines: []CreateARCreditNoteLineInput{{ProductID: 1, Quantity: 1, UnitPrice: 100}},
	}
}

// TestCreateCreditNoteRequiresConfirmedReturnUnderLock: the return row is
// locked and must be CONFIRMED (a DRAFT one is ErrReturnNotConfirmed, an
// ErrInvalidStatus), then a live credit note for it is ErrCreditNoteExists;
// neither inserts.
func TestCreateCreditNoteRequiresConfirmedReturnUnderLock(t *testing.T) {
	ctx := context.Background()

	draft := &createNoteTx{status: "DRAFT"}
	_, err := createCreditNoteTx(ctx, draft, creditNoteInputForReturn(5))
	require.ErrorIs(t, err, ErrReturnNotConfirmed)
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.Equal(t, []string{"lock-return:5"}, draft.calls, "no insert for a return that is not confirmed")

	taken := &createNoteTx{status: "CONFIRMED", existing: true}
	_, err = createCreditNoteTx(ctx, taken, creditNoteInputForReturn(5))
	require.ErrorIs(t, err, ErrCreditNoteExists)
	require.Equal(t, []string{"lock-return:5", "exists:5"}, taken.calls)

	ok := &createNoteTx{status: "CONFIRMED"}
	note, err := createCreditNoteTx(ctx, ok, creditNoteInputForReturn(5))
	require.NoError(t, err)
	require.Equal(t, int64(77), note.ID)
	require.InDelta(t, 100, note.Total, 1e-9)
	require.Equal(t, []string{"lock-return:5", "exists:5", "insert"}, ok.calls)
}
