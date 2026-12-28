package integration

import (
	"context"
	"fmt"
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
	d := arInvoiceDocument(invoice.ID, invoice.Number)
	whose, err := h.booksOf(ctx, tx, d.owner, d.id)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, postingDate)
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
	total, err := inBase(invoice.Total, invoice)
	if err != nil || total == 0 { // worth less than half a cent
		return err
	}
	taxAmount, err := inBase(invoice.TaxAmount, invoice)
	if err != nil {
		return err
	}
	lines := []journals.PostingLineInput{{AccountID: receivable, Debit: total}, {AccountID: revenue, Credit: round2(total - taxAmount)}}
	if taxAmount > 0 {
		tax, err := h.resolveAccount(ctx, "AR", "ar.invoice.tax")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: tax, Credit: taxAmount})
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: postingDate, SourceModule: d.module, SourceID: d.sourceID(), Memo: d.memo, PostedBy: pointerValue(invoice.PostedBy), Lines: lines})
}

// inBase converts an amount of an invoice, or of a credit note for it, to the base currency at
// the rate that the invoice was posted with. Tax documents do the same.
func inBase(amount float64, invoice *ar.ARInvoice) (float64, error) {
	part, err := fx.FromLegacyFloat(amount, 4)
	if err != nil {
		return 0, err
	}
	whole, err := fx.FromLegacyFloat(invoice.Total, 2)
	if err != nil {
		return 0, err
	}
	base, err := fx.ParseDecimal(invoice.BaseAmount.String())
	if worthless := err == nil && base.IsZero() && invoice.BaseCurrency != "" && invoice.Currency != invoice.BaseCurrency; !worthless && (err != nil || base.Cmp(fx.Decimal{}) <= 0) {
		base = whole // posted before amounts had a rate
	}
	return fx.Share(part, whole, base).Float64(), nil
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
	whose, err := h.booksOf(ctx, tx, ownerOfCreditNote, note.ID)
	if err != nil {
		return err
	}
	period, err := h.periodRepo.FindOpenPeriodByDate(ctx, whose.Company, postingDate)
	if err != nil {
		return err
	}
	receivable, err := h.resolveAccount(ctx, "AR", "ar.invoice.ar")
	if err != nil {
		return err
	}
	revenue := note.AccountID // chosen, on an invoice that was sold in the old books
	if revenue == 0 {
		if revenue, err = h.resolveAccount(ctx, "AR", "ar.invoice.revenue"); err != nil {
			return err
		}
	}
	total, err := inBase(note.Total, invoice)
	if err != nil {
		return err
	}
	taxAmount, err := inBase(note.TaxAmount, invoice)
	if err != nil {
		return err
	}
	leftover, err := leftoverOf(ctx, tx, fx.ARCreditNote, note.ID, invoice.ID)
	if err != nil {
		return err
	}
	if total = round2(total + leftover); total == 0 && taxAmount == 0 { // less than what rounding the invoice took
		return nil
	}
	lines := []journals.PostingLineInput{{AccountID: revenue, Debit: round2(total - taxAmount)}, {AccountID: receivable, Credit: total}}
	if taxAmount > 0 {
		tax, err := h.resolveAccount(ctx, "AR", "ar.invoice.tax")
		if err != nil {
			return err
		}
		lines = append(lines, journals.PostingLineInput{AccountID: tax, Debit: taxAmount})
	}
	return h.postTx(ctx, tx, journals.PostingInput{CompanyID: whose.Company, BranchID: whose.Branch, Warehouse: whose.Warehouse, PeriodID: period.ID, Date: postingDate, SourceModule: "AR.CREDIT_NOTE",
		SourceID: uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("ARCN:%d", note.ID))), Memo: fmt.Sprintf("AR Credit Note %s", note.Number), PostedBy: pointerValue(note.PostedBy), Lines: lines})
}

func pointerValue(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

var _ ar.AccountingServicePort = (*Hooks)(nil)
