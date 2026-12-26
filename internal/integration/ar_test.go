package integration

import (
	"context"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/stretchr/testify/require"
)

type ledgerCapture struct{ postings []journals.PostingInput }

func (l *ledgerCapture) PostJournal(_ context.Context, input journals.PostingInput) (journals.JournalEntry, error) {
	l.postings = append(l.postings, input)
	return journals.JournalEntry{}, nil
}

type periodFake struct{ period periods.Period }

func (f periodFake) FindOpenPeriodByDate(context.Context, int64, time.Time) (periods.Period, error) {
	return f.period, nil
}

type mappingFake map[string]int64

func (f mappingFake) Get(_ context.Context, _ int64, _ string, key string) (mappings.AccountMapping, error) {
	return mappings.AccountMapping{Key: key, AccountID: f[key]}, nil
}

func openPeriod(day time.Time) periodFake {
	return periodFake{period: periods.Period{ID: 1, StartDate: day, EndDate: day, Status: periods.PeriodStatusOpen}}
}

func money(amount string) accountingmoney.Money { return accountingmoney.Must(amount, 2) }

// TestReceivablesPostAtTheRateOfTheInvoice uses an invoice of 110 that was
// posted at 1100 in the base currency.
func TestReceivablesPostAtTheRateOfTheInvoice(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	ledger, ctx := &txLedgerCapture{t: t}, context.Background()
	hooks := ownedHooks(ledger, openPeriod(postedAt), mappingFake{"ar.invoice.ar": 10, "ar.invoice.revenue": 20, "ar.invoice.tax": 30, "ar.payment.ar": 10, "ar.payment.cash": 40})
	invoice := &ar.ARInvoice{ID: 8, Number: "INV-8", Subtotal: 100, TaxAmount: 10, Total: 110, BaseAmount: money("1100"), PostedAt: &postedAt}

	require.NoError(t, hooks.CreateARPostingJournalTx(ctx, &hooksFakeTx{}, invoice))
	require.NoError(t, hooks.CreateARCreditNoteJournalTx(ctx, &hooksFakeTx{}, &ar.ARCreditNote{ID: 9, Number: "CN-9", Subtotal: 20, TaxAmount: 2, Total: 22, PostedAt: &postedAt}, invoice))
	require.NoError(t, hooks.CreateARPaymentJournalTx(ctx, &hooksFakeTx{}, &ar.ARPayment{ID: 7, Number: "PAY-7", Amount: 88, BaseAmount: money("900"), PaidAt: postedAt, CreatedBy: 3}))
	require.Len(t, ledger.postings, 3)
	require.Equal(t, []journals.PostingLineInput{{AccountID: 10, Debit: 1100}, {AccountID: 20, Credit: 1000}, {AccountID: 30, Credit: 100}}, ledger.postings[0].Lines)
	require.Equal(t, []journals.PostingLineInput{{AccountID: 20, Debit: 200}, {AccountID: 10, Credit: 220}, {AccountID: 30, Debit: 20}}, ledger.postings[1].Lines)
	require.Equal(t, []journals.PostingLineInput{{AccountID: 40, Debit: 900}, {AccountID: 10, Credit: 900}}, ledger.postings[2].Lines)
	require.EqualValues(t, 3, ledger.postings[2].PostedBy)

	require.NoError(t, hooks.ReverseARInvoiceJournalTx(ctx, &hooksFakeTx{}, invoice, 5))
	require.Equal(t, ledger.postings[0].SourceID, ledger.reversals[0].SourceID, "the journal of the invoice")
	require.Equal(t, ledger.postings[0].SourceModule, ledger.reversals[0].SourceModule)
	require.EqualValues(t, 5, ledger.reversals[0].PostedBy)
}

// TestWorthNothing: what is worth less than half a cent in the currency of the company has no entry, and
// certainly not one of its foreign amount.
func TestWorthNothing(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	ledger, ctx := &txLedgerCapture{t: t}, context.Background()
	hooks := ownedHooks(ledger, openPeriod(postedAt), mappingFake{"ar.invoice.ar": 10, "ar.invoice.revenue": 20, "ar.invoice.tax": 30})
	tiny := &ar.ARInvoice{ID: 8, Number: "INV-8", Subtotal: 40, Total: 40, Currency: "VND", BaseCurrency: "USD", BaseAmount: money("0"), PostedAt: &postedAt}
	require.NoError(t, hooks.CreateARPostingJournalTx(ctx, &hooksFakeTx{}, tiny))
	invoice := &ar.ARInvoice{ID: 9, Number: "INV-9", Subtotal: 110, Total: 110, Currency: "VND", BaseCurrency: "USD", BaseAmount: money("0.01"), PostedAt: &postedAt}
	require.NoError(t, hooks.CreateARCreditNoteJournalTx(ctx, &hooksFakeTx{}, &ar.ARCreditNote{ID: 9, Number: "CN-9", Subtotal: 20, Total: 20, PostedAt: &postedAt}, invoice))
	require.Empty(t, ledger.postings)
	// One of an early release had no rate and was in the currency of the company.
	early := &ar.ARInvoice{ID: 10, Number: "INV-10", Subtotal: 40, Total: 40, PostedAt: &postedAt}
	require.NoError(t, hooks.CreateARPostingJournalTx(ctx, &hooksFakeTx{}, early))
	require.EqualValues(t, 40, ledger.postings[0].Lines[0].Debit)
}

// TestVoidingADocumentWithoutAJournal has nothing to take back.
func TestVoidingADocumentWithoutAJournal(t *testing.T) {
	ledger := &txLedgerCapture{t: t, err: accountingshared.ErrJournalNotFound}
	hooks := ownedHooks(ledger, openPeriod(time.Now()), mappingFake{})
	require.NoError(t, hooks.HandleAPInvoiceVoided(context.Background(), &hooksFakeTx{}, procurement.APInvoiceVoidedEvent{ID: 1, Number: "BILL-1"}))
	ledger.err = accountingshared.ErrPeriodLocked
	require.ErrorIs(t, hooks.HandleAPInvoiceVoided(context.Background(), &hooksFakeTx{}, procurement.APInvoiceVoidedEvent{ID: 1, Number: "BILL-1"}), accountingshared.ErrPeriodLocked)
}

func TestReturnInventoryReversesCOGS(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	ledger := &txLedgerCapture{t: t}
	hooks := ownedHooks(ledger, periodFake{period: periods.Period{ID: 1, StartDate: postedAt, EndDate: postedAt, Status: periods.PeriodStatusOpen}}, mappingFake{
		"inventory.adjustment.inventory": 40, "ar.return.cogs": 50,
	})

	require.NoError(t, hooks.HandleInventoryAdjustmentPosted(context.Background(), &hooksFakeTx{}, inventory.AdjustmentPostedEvent{Code: "RDO-1", ProductID: 7, Qty: 3, UnitCost: 25, PostedAt: postedAt, RefModule: "RETURN_DELIVERY", RefID: "4"}))
	require.Len(t, ledger.postings, 1)
	require.Equal(t, []journals.PostingLineInput{{AccountID: 40, Debit: 75}, {AccountID: 50, Credit: 75}}, ledger.postings[0].Lines)
}

// TestPayablesPostWhatTheyAreFor: an invoice for nothing received or ordered is
// an expense, and a note for returned goods settles what the return booked.
// TestAnInvoiceSettlesWhereItsGoodsAre covers receipts and orders.
func TestPayablesPostWhatTheyAreFor(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	mapping := mappingFake{"ap.invoice.expense": 11, "ap.invoice.ap": 20, "ap.debit_note.ap": 20, "ap.debit_note.expense": 11, "grn.grir": 30, "ap.payment.ap": 20, "ap.payment.cash": 40}
	ledger := &txLedgerCapture{t: t}
	hooks, ctx, tx := ownedHooks(ledger, openPeriod(postedAt), mapping), context.Background(), &hooksFakeTx{}
	require.NoError(t, hooks.HandleAPInvoicePosted(ctx, tx, procurement.APInvoicePostedEvent{ID: 3, Number: "BILL-3", Total: 100, PostedAt: postedAt, PostedBy: 7}))
	require.NoError(t, hooks.HandleDebitNotePosted(ctx, tx, procurement.DebitNotePostedEvent{ID: 9, Number: "DN-9", BaseAmount: 30, PostedAt: postedAt, PostedBy: 7}))
	require.NoError(t, hooks.HandleDebitNotePosted(ctx, tx, procurement.DebitNotePostedEvent{ID: 10, Number: "DN-10", GRNID: 4, GoodsReturnID: 2, BaseAmount: 30, PostedAt: postedAt, PostedBy: 7}))
	require.NoError(t, hooks.HandleAPPaymentPosted(ctx, tx, procurement.APPaymentPostedEvent{ID: 5, Number: "APPAY-5", BaseAmount: 70, PaidAt: postedAt, PostedBy: 7}))
	for i, want := range [][]journals.PostingLineInput{
		{{AccountID: 11, Debit: 100}, {AccountID: 20, Credit: 100}},
		{{AccountID: 20, Debit: 30}, {AccountID: 11, Credit: 30}},
		{{AccountID: 20, Debit: 30}, {AccountID: 30, Credit: 30}},
		{{AccountID: 20, Debit: 70}, {AccountID: 40, Credit: 70}},
	} {
		require.Equal(t, want, ledger.postings[i].Lines)
		require.EqualValues(t, 7, ledger.postings[i].PostedBy)
	}
}

// TestHooksFailWithoutLedger: hooks without their ledger refuse, so that no
// document is posted without a journal.
func TestHooksFailWithoutLedger(t *testing.T) {
	postedAt := time.Date(2026, 7, 30, 9, 0, 0, 0, time.UTC)
	period, mapping := openPeriod(postedAt), mappingFake{}
	invoice := &ar.ARInvoice{ID: 8, Number: "INV-8", Subtotal: 100, Total: 100, PostedAt: &postedAt}
	for name, hooks := range map[string]*Hooks{
		"nil hooks":             nil,
		"no ledger":             ownedHooks(nil, period, mapping),
		"no period repository":  ownedHooks(&txLedgerCapture{t: t}, nil, mapping),
		"no mapping repository": ownedHooks(&txLedgerCapture{t: t}, period, nil),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for _, err := range []error{
				hooks.CreateARPostingJournalTx(ctx, nil, invoice),
				hooks.ReverseARInvoiceJournalTx(ctx, nil, invoice, 1),
				hooks.CreateARCreditNoteJournalTx(ctx, nil, &ar.ARCreditNote{ID: 9, Total: 20, PostedAt: &postedAt}, invoice),
				hooks.CreateARPaymentJournalTx(ctx, nil, &ar.ARPayment{ID: 1, BaseAmount: money("5"), PaidAt: postedAt}),
				hooks.HandleAPInvoicePosted(ctx, nil, procurement.APInvoicePostedEvent{ID: 3, Total: 100, PostedAt: postedAt}),
				hooks.HandleAPInvoiceVoided(ctx, nil, procurement.APInvoiceVoidedEvent{ID: 3}),
				hooks.HandleAPPaymentPosted(ctx, nil, procurement.APPaymentPostedEvent{ID: 3, BaseAmount: 5, PaidAt: postedAt}),
				hooks.HandleDebitNotePosted(ctx, nil, procurement.DebitNotePostedEvent{ID: 3, BaseAmount: 5, PostedAt: postedAt}),
			} {
				require.ErrorIs(t, err, ErrLedgerNotConfigured)
			}
		})
	}
}
