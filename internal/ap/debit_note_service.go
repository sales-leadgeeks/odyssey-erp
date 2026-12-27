package ap

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

var (
	ErrDebitNoteNotFound   = errors.New("ap: debit note not found")
	ErrDebitExceedsBalance = errors.New("ap: debit note exceeds invoice balance")
)

// CreateAPDebitNotesFromReturn makes drafts of what a supplier has to credit for goods that
// went back, one for each invoice that they were billed on.
func (s *Service) CreateAPDebitNotesFromReturn(ctx context.Context, input CreateAPDebitNoteFromReturnInput) ([]APDebitNote, error) {
	return s.repo.CreateAPDebitNotesFromReturn(ctx, input)
}

// ownDebitNote loads a debit note on an invoice of the company.
func (s *Service) ownDebitNote(ctx context.Context, companyID, id int64) (*APDebitNote, APInvoice, error) {
	note, err := s.repo.GetAPDebitNote(ctx, companyID, id)
	if err != nil {
		return nil, APInvoice{}, err
	}
	invoice, err := s.repo.GetAPInvoice(ctx, companyID, note.APInvoiceID)
	if errors.Is(err, ErrInvoiceNotFound) {
		err = ErrDebitNoteNotFound
	}
	return note, invoice, err
}

func (s *Service) GetAPDebitNoteWithDetails(ctx context.Context, companyID, id int64) (*APDebitNoteWithDetails, error) {
	if _, _, err := s.ownDebitNote(ctx, companyID, id); err != nil {
		return nil, err
	}
	return s.repo.GetAPDebitNoteWithDetails(ctx, companyID, id)
}

func (s *Service) ListAPDebitNotes(ctx context.Context, req ListAPDebitNotesRequest) ([]APDebitNote, error) {
	if req.Limit == 0 {
		req.Limit = 50
	}
	return s.repo.ListAPDebitNotes(ctx, req)
}

func (s *Service) PostAPDebitNote(ctx context.Context, input PostAPDebitNoteInput) error {
	note, invoice, err := s.ownDebitNote(ctx, input.CompanyID, input.DebitNoteID)
	if err != nil {
		return err
	}
	if note.Status == APDebitNoteStatusPosted {
		return nil
	}
	if note.Status != APDebitNoteStatusDraft {
		return ErrInvalidStatus
	}
	if invoice.Status != APStatusPosted && invoice.Status != APStatusPaid {
		return ErrInvalidStatus
	}
	base := moneyFloat(invoice.BaseAmount)
	if base == 0 {
		base = invoice.Total // an invoice of an earlier release
	}
	value, err := baseShare(note.Total, invoice.Total, base)
	if err != nil {
		return err
	}
	taxValue, err := baseShare(note.TaxAmount, invoice.Total, base)
	if err != nil {
		return err
	}
	evt := procurement.DebitNotePostedEvent{ID: note.ID, Number: note.Number, SupplierID: note.SupplierID, APInvoiceID: invoice.ID, BaseAmount: value, BaseTax: taxValue, AccountID: note.AccountID, PostedAt: time.Now(), PostedBy: input.PostedBy}
	if invoice.GRNID != nil {
		evt.GRNID = *invoice.GRNID
	}
	if invoice.POID != nil {
		evt.POID = *invoice.POID
	}
	if note.GoodsReturnGRNID != nil {
		evt.GoodsReturnID = *note.GoodsReturnGRNID
	}
	untax := func(ctx context.Context, tx pgx.Tx, net fx.Decimal) error {
		return s.untax(ctx, tx, invoice.ID, &net, input.PostedBy)
	}
	if err := s.repo.PostAPDebitNote(ctx, input.CompanyID, note.ID, invoice.ID, input.PostedBy, note.Total, note.Subtotal, untax, s.free, func(ctx context.Context, tx pgx.Tx) error {
		if s.integration == nil {
			return nil
		}
		return s.integration.HandleDebitNotePosted(ctx, tx, evt)
	}); err != nil {
		return err
	}
	if s.tax != nil && note.AccountID == 0 { // the tax of an invoice from the old books is corrected there
		taxLater(ctx, "debit note", note.ID, s.tax.RecordAPDebitNote(ctx, input.CompanyID, note.ID, input.PostedBy))
	}
	return nil
}

func (s *Service) VoidAPDebitNote(ctx context.Context, input VoidAPDebitNoteInput) error {
	if input.VoidReason == "" {
		return errors.New("ap: void reason required")
	}
	note, _, err := s.ownDebitNote(ctx, input.CompanyID, input.DebitNoteID)
	if err != nil {
		return err
	}
	if note.Status != APDebitNoteStatusDraft {
		return ErrInvalidStatus
	}
	return s.repo.VoidAPDebitNote(ctx, input.CompanyID, note.ID, input.VoidedBy, input.VoidReason)
}
