package integration

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// CreateARPostingJournalTx posts the accounting entry of a customer invoice on
// the transaction that posts it.
func (h *Hooks) CreateARPostingJournalTx(ctx context.Context, tx pgx.Tx, invoice *ar.ARInvoice) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	postingDate := time.Now()
	if invoice.PostedAt != nil {
		postingDate = *invoice.PostedAt
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, postingDate)
	if err != nil {
		return err
	}
	receivable, err := h.resolveAccount(ctx, "AR", "ar.invoice.ar")
	if err != nil {
		return err
	}
	revenue, err := h.resolveAccount(ctx, "AR", "ar.invoice.revenue")
	if err != nil {
		return err
	}
	d, rate := arInvoiceDocument(invoice.ID, invoice.Number), baseRate(invoice)
	total, taxAmount := round2(invoice.Total*rate), round2(invoice.TaxAmount*rate)
	lines := []journals.PostingLineInput{{AccountID: receivable, Debit: total}, {AccountID: revenue, Credit: round2(total - taxAmount)}}
	if taxAmount > 0 {
		tax, err := h.resolveAccount(ctx, "AR", "ar.invoice.tax")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: tax, Credit: taxAmount})
	}
	company, err := h.companyOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: company, PeriodID: period.ID, Date: postingDate, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: pointerValue(invoice.PostedBy), Lines: lines})
}

// baseRate converts the amounts of an invoice to the base currency at the rate
// it was posted with.
func baseRate(invoice *ar.ARInvoice) float64 {
	if invoice == nil || invoice.Total == 0 {
		return 1
	}
	if base, err := strconv.ParseFloat(invoice.BaseAmount.String(), 64); err == nil && base > 0 {
		return base / invoice.Total
	}
	return 1
}

// ReverseARInvoiceJournalTx takes back the journal of a voided invoice.
func (h *Hooks) ReverseARInvoiceJournalTx(ctx context.Context, tx pgx.Tx, invoice *ar.ARInvoice, actorID int64) error {
	return h.reverseTx(ctx, tx, arInvoiceDocument(invoice.ID, invoice.Number), actorID)
}

// CreateARCreditNoteJournalTx posts a credit note on the transaction that posts
// it, at the rate of the invoice it credits.
func (h *Hooks) CreateARCreditNoteJournalTx(ctx context.Context, tx pgx.Tx, note *ar.ARCreditNote, invoice *ar.ARInvoice) error {
	h = h.on(tx)
	if err := h.ledgerReady(); err != nil {
		return err
	}
	postingDate := time.Now()
	if note.PostedAt != nil {
		postingDate = *note.PostedAt
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, postingDate)
	if err != nil {
		return err
	}
	receivable, err := h.resolveAccount(ctx, "AR", "ar.invoice.ar")
	if err != nil {
		return err
	}
	revenue, err := h.resolveAccount(ctx, "AR", "ar.invoice.revenue")
	if err != nil {
		return err
	}
	rate := baseRate(invoice)
	total, taxAmount := round2(note.Total*rate), round2(note.TaxAmount*rate)
	if base, err := fx.ParseDecimal(invoice.BaseAmount.String()); err == nil && !base.IsZero() {
		part, err := fx.FromLegacyFloat(note.Total, 2)
		if err != nil {
			return err
		}
		whole, err := fx.FromLegacyFloat(invoice.Total, 2)
		if err != nil {
			return err
		}
		total = fx.Share(part, whole, base).Float64() // as fx.TakeLeftover values it
	}
	leftover, err := leftoverOf(ctx, tx, fx.ARCreditNote, note.ID, invoice.ID)
	if err != nil {
		return err
	}
	total = round2(total + leftover)
	lines := []journals.PostingLineInput{{AccountID: revenue, Debit: round2(total - taxAmount)}, {AccountID: receivable, Credit: total}}
	if taxAmount > 0 {
		tax, err := h.resolveAccount(ctx, "AR", "ar.invoice.tax")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: tax, Debit: taxAmount})
	}
	company, err := h.companyOf(ctx, tx, ownerOfCreditNote, note.ID)
	if err != nil {
		return err
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: company, PeriodID: period.ID, Date: postingDate, SourceModule: "AR.CREDIT_NOTE",
		SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("ARCN:%d", note.ID))), Memo: fmt.Sprintf("AR Credit Note %s", note.Number), PostedBy: pointerValue(note.PostedBy), Lines: lines})
}

func pointerValue(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

var _ ar.AccountingServicePort = (*Hooks)(nil)
