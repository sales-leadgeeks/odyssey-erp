package integration

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// txLedgerCapture records postings made on a caller transaction and fails
// the test if anything posts on its own connection.
type txLedgerCapture struct {
	t        *testing.T
	postings []journals.PostingInput
	txs      []pgx.Tx
	err      error
}

func (l *txLedgerCapture) PostJournal(context.Context, journals.PostingInput) (journals.JournalEntry, error) {
	l.t.Fatal("the Tx hook must not post on its own connection")
	return journals.JournalEntry{}, nil
}

func (l *txLedgerCapture) PostJournalInTx(_ context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error) {
	l.postings = append(l.postings, input)
	l.txs = append(l.txs, tx)
	return journals.JournalEntry{}, l.err
}

type hooksFakeTx struct{ pgx.Tx }

func newTxHooks(ledger Ledger, postedAt time.Time) *Hooks {
	return NewHooks(ledger, periodFake{period: periods.Period{ID: 1, StartDate: postedAt, EndDate: postedAt, Status: periods.PeriodStatusOpen}}, mappingFake{
		"inventory.adjustment.inventory": 40, "inventory.adjustment.gain": 41, "inventory.adjustment.loss": 42, "ar.return.cogs": 50,
	})
}

// TestInventoryAdjustmentTxPostsInCallerTx: the Tx variant posts the same
// journal as HandleInventoryAdjustmentPosted, through PostJournalInTx on the
// given transaction.
func TestInventoryAdjustmentTxPostsInCallerTx(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	plain := &ledgerCapture{}
	txLedger := &txLedgerCapture{t: t}
	callerTx := &hooksFakeTx{}

	for _, evt := range []inventory.AdjustmentPostedEvent{
		{Code: "DO-1-C-7", ProductID: 7, Qty: -2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1", ActorID: 3},
		{Code: "DO-1-X-7", ProductID: 7, Qty: 2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1", ActorID: 3},
		{Code: "RDO-R1-C-3", ProductID: 7, Qty: 3, UnitCost: 25, PostedAt: postedAt, RefModule: "RETURN_DELIVERY", RefID: "4", ActorID: 3},
	} {
		require.NoError(t, newTxHooks(plain, postedAt).HandleInventoryAdjustmentPosted(context.Background(), evt))
		require.NoError(t, newTxHooks(txLedger, postedAt).HandleInventoryAdjustmentPostedTx(context.Background(), callerTx, evt))
	}
	require.Len(t, txLedger.postings, 3)
	for i := range txLedger.postings {
		// The in-transaction audit row needs a real actor: the movement's.
		require.Equal(t, int64(3), txLedger.postings[i].PostedBy)
		require.Zero(t, plain.postings[i].PostedBy, "the plain variant is unchanged")
		txLedger.postings[i].PostedBy = 0
	}
	require.Equal(t, plain.postings, txLedger.postings, "otherwise the Tx variant posts the same journals")
	for _, tx := range txLedger.txs {
		require.Same(t, callerTx, tx, "on the caller's transaction")
	}
}

// TestInventoryAdjustmentTxSourceConflictFails (momus round 3 C6): a source
// link conflict inside the caller transaction has already aborted it, so the
// hook returns the error instead of reporting success.
func TestInventoryAdjustmentTxSourceConflictFails(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	txLedger := &txLedgerCapture{t: t, err: accountingshared.ErrSourceAlreadyLinked}
	err := newTxHooks(txLedger, postedAt).HandleInventoryAdjustmentPostedTx(context.Background(), &hooksFakeTx{},
		inventory.AdjustmentPostedEvent{Code: "DO-1-C-7", ProductID: 7, Qty: -2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1"})
	require.ErrorIs(t, err, accountingshared.ErrSourceAlreadyLinked)
}

// TestInventoryAdjustmentTxNeedsTransactionalLedger: a ledger that cannot
// post on the caller's transaction is an error, not a silent skip.
func TestInventoryAdjustmentTxNeedsTransactionalLedger(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	err := newTxHooks(&ledgerCapture{}, postedAt).HandleInventoryAdjustmentPostedTx(context.Background(), &hooksFakeTx{},
		inventory.AdjustmentPostedEvent{Code: "DO-1-C-7", ProductID: 7, Qty: -2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1"})
	require.ErrorContains(t, err, "caller transaction")
}
