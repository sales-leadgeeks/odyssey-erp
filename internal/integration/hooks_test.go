package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	t         *testing.T
	postings  []journals.PostingInput
	reversals []journals.SourceReversal
	has       map[string]bool // modules whose documents have a journal
	txs       []pgx.Tx
	err       error
}

func (l *txLedgerCapture) PostJournal(context.Context, journals.PostingInput) (journals.JournalEntry, error) {
	l.t.Fatal("the Tx hook must not post on its own connection")
	return journals.JournalEntry{}, nil
}

func (l *txLedgerCapture) PostJournalInTx(_ context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error) {
	if input.CompanyID != ownCompany {
		l.t.Errorf("%s is posted for company %d", input.SourceModule, input.CompanyID)
	}
	l.postings = append(l.postings, input)
	l.txs = append(l.txs, tx)
	return journals.JournalEntry{}, l.err
}

func (l *txLedgerCapture) ReverseSourceInTx(_ context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error) {
	if in.CompanyID != ownCompany {
		l.t.Errorf("%s is reversed for company %d", in.SourceModule, in.CompanyID)
	}
	l.reversals = append(l.reversals, in)
	l.txs = append(l.txs, tx)
	return journals.JournalEntry{}, l.err
}

func (l *txLedgerCapture) HasSourceInTx(_ context.Context, _ pgx.Tx, module string, _ uuid.UUID) (bool, error) {
	return l.has[module], nil
}

type hooksFakeTx struct{ pgx.Tx }

// QueryRow answers fx.TakeLeftover: rounding leaves nothing. No order holds any material, and no payment names a bank account.
func (hooksFakeTx) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if strings.Contains(query, "JOIN bank_accounts") {
		return noRow{}
	}
	return nothingLeft{}
}

type noRow struct{}

func (noRow) Scan(...any) error { return pgx.ErrNoRows }

type nothingLeft struct{}

func (nothingLeft) Scan(dest ...any) error {
	switch to := dest[0].(type) {
	case *string:
		*to = "0"
	case *float64:
		*to = 0
	}
	return nil
}

const ownCompany = 5

// ownedHooks are hooks whose documents all belong to one company.
func ownedHooks(ledger Ledger, periods PeriodRepository, mappings AccountMappingRepository) *Hooks {
	hooks := NewHooks(ledger, periods, mappings)
	hooks.owns = func(owner, int64) (int64, error) { return ownCompany, nil }
	return hooks
}

func newTxHooks(ledger Ledger, postedAt time.Time) *Hooks {
	return ownedHooks(ledger, periodFake{period: periods.Period{ID: 1, StartDate: postedAt, EndDate: postedAt, Status: periods.PeriodStatusOpen}}, mappingFake{
		"inventory.adjustment.inventory": 40, "inventory.adjustment.gain": 41, "inventory.adjustment.loss": 42, "ar.return.cogs": 50, "inventory.maintenance.expense": 60,
	})
}

// TestInventoryAdjustmentPostsInCallerTx: the journal is posted on the given
// transaction, for the user of the movement.
func TestInventoryAdjustmentPostsInCallerTx(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	ledger := &txLedgerCapture{t: t}
	callerTx := &hooksFakeTx{}
	for _, tc := range []struct {
		evt           inventory.AdjustmentPostedEvent
		debit, credit int64
		amount        float64
	}{
		{inventory.AdjustmentPostedEvent{Code: "DO-1-C-7", Qty: -2}, 42, 40, 50},
		{inventory.AdjustmentPostedEvent{Code: "DO-1-X-7", Qty: 2}, 40, 41, 50},
		{inventory.AdjustmentPostedEvent{Code: "RDO-R1-C-3", Qty: 3, RefModule: "RETURN_DELIVERY", RefID: "4"}, 40, 50, 75},
		{inventory.AdjustmentPostedEvent{Code: "CMMS-PART-1", Qty: -2, RefModule: "MAINTENANCE"}, 60, 40, 50},
		{inventory.AdjustmentPostedEvent{Code: "CMMS-PART-1-BACK-1", Qty: 1, RefModule: "MAINTENANCE"}, 40, 60, 25},
	} {
		tc.evt.ProductID, tc.evt.UnitCost, tc.evt.PostedAt, tc.evt.ActorID = 7, 25, postedAt, 3
		ledger.postings, ledger.txs = nil, nil
		require.NoError(t, newTxHooks(ledger, postedAt).HandleInventoryAdjustmentPosted(context.Background(), callerTx, tc.evt))
		require.Len(t, ledger.postings, 1)
		require.Same(t, callerTx, ledger.txs[0])
		require.EqualValues(t, 3, ledger.postings[0].PostedBy)
		require.Equal(t, []journals.PostingLineInput{{AccountID: tc.debit, Debit: tc.amount}, {AccountID: tc.credit, Credit: tc.amount}}, ledger.postings[0].Lines)
	}
}

// TestInventoryAdjustmentTxSourceConflictFails (momus round 3 C6): a source
// link conflict inside the caller transaction has already aborted it, so the
// hook returns the error instead of reporting success.
func TestInventoryAdjustmentTxSourceConflictFails(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	txLedger := &txLedgerCapture{t: t, err: accountingshared.ErrSourceAlreadyLinked}
	err := newTxHooks(txLedger, postedAt).HandleInventoryAdjustmentPosted(context.Background(), &hooksFakeTx{},
		inventory.AdjustmentPostedEvent{Code: "DO-1-C-7", ProductID: 7, Qty: -2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1"})
	require.ErrorIs(t, err, accountingshared.ErrSourceAlreadyLinked)
}

// TestInventoryAdjustmentTxNeedsTransactionalLedger: a ledger that cannot
// post on the caller's transaction is an error, not a silent skip.
func TestInventoryAdjustmentTxNeedsTransactionalLedger(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	err := newTxHooks(&ledgerCapture{}, postedAt).HandleInventoryAdjustmentPosted(context.Background(), &hooksFakeTx{},
		inventory.AdjustmentPostedEvent{Code: "DO-1-C-7", ProductID: 7, Qty: -2, UnitCost: 25, PostedAt: postedAt, RefModule: "DELIVERY", RefID: "1"})
	require.ErrorContains(t, err, "caller transaction")
}
