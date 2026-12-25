package ap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

var (
	ErrDebitNoteNotFound   = errors.New("ap: debit note not found")
	ErrDebitExceedsBalance = errors.New("ap: debit note exceeds invoice balance")
)

func (s *Service) CreateAPDebitNoteFromReturn(ctx context.Context, input CreateAPDebitNoteFromReturnInput) (*APDebitNote, error) {
	if s.procurementService == nil {
		return nil, errors.New("ap: procurement service not configured")
	}
	returned, err := s.procurementService.GetGoodsReturnGRN(ctx, input.GoodsReturnGRNID)
	if err != nil {
		return nil, err
	}
	if returned.Status != procurement.GoodsReturnStatusConfirmed {
		return nil, errors.New("ap: goods return must be confirmed")
	}
	invoices, err := s.repo.ListAPInvoices(ctx, ListAPInvoicesRequest{CompanyID: input.CompanyID, SupplierID: returned.SupplierID})
	if err != nil {
		return nil, err
	}
	var invoice APInvoice
	for _, candidate := range invoices {
		if candidate.GRNID != nil && *candidate.GRNID == returned.GRNID {
			invoice = candidate
			break
		}
	}
	if invoice.ID == 0 {
		return nil, errors.New("ap: no invoice exists for returned GRN")
	}
	if invoice.Status != APStatusPosted && invoice.Status != APStatusPaid {
		return nil, ErrInvalidStatus
	}
	details, err := s.repo.GetAPInvoiceWithDetails(ctx, invoice.ID)
	if err != nil {
		return nil, err
	}
	invoiceLines := make(map[int64]APInvoiceLine, len(details.Lines))
	for _, line := range details.Lines {
		if line.GRNLineID != nil {
			invoiceLines[*line.GRNLineID] = line
		}
	}
	lines := make([]CreateAPDebitNoteLineInput, 0, len(returned.Lines))
	for _, returnedLine := range returned.Lines {
		invoiceLine, ok := invoiceLines[returnedLine.GRNLineID]
		if !ok || invoiceLine.ProductID != returnedLine.ProductID {
			return nil, fmt.Errorf("ap: returned GRN line %d is not invoiced", returnedLine.GRNLineID)
		}
		if returnedLine.QuantityReturned > invoiceLine.Quantity {
			return nil, errors.New("ap: returned quantity exceeds invoiced quantity")
		}
		invoiceLineID := invoiceLine.ID
		returnLineID := returnedLine.ID
		lines = append(lines, CreateAPDebitNoteLineInput{APInvoiceLineID: &invoiceLineID, GoodsReturnGRNLineID: &returnLineID, ProductID: returnedLine.ProductID, Description: invoiceLine.Description, Quantity: returnedLine.QuantityReturned, UnitPrice: invoiceLine.UnitPrice, DiscountPct: invoiceLine.DiscountPct, TaxPct: invoiceLine.TaxPct})
	}
	if err := s.wasBilled(ctx, invoice, lines); err != nil {
		return nil, err
	}
	returnID := returned.ID
	return s.repo.CreateAPDebitNote(ctx, CreateAPDebitNoteInput{SupplierID: invoice.SupplierID, APInvoiceID: invoice.ID, GoodsReturnGRNID: &returnID, Currency: invoice.Currency, Reason: input.Reason, CreatedBy: input.CreatedBy, Lines: lines})
}

// wasBilled refuses a note for goods that went back before the supplier billed them: what is
// billed of a product may not fall below what was kept.
func (s *Service) wasBilled(ctx context.Context, invoice APInvoice, lines []CreateAPDebitNoteLineInput) error {
	if invoice.POID == nil {
		return nil
	}
	facts, err := s.repo.OrderFacts(ctx, *invoice.POID)
	if err != nil {
		return err
	}
	noted := map[int64]fx.Decimal{}
	for _, line := range lines {
		quantity, err := fx.FromLegacyFloat(line.Quantity, 4)
		if err != nil {
			return err
		}
		noted[line.ProductID] = noted[line.ProductID].Add(quantity)
	}
	for _, fact := range facts {
		if quantity, ok := noted[fact.ProductID]; ok && quantity.Cmp(fact.Billed.Sub(fact.Received)) > 0 {
			return ErrNotBilled
		}
	}
	return nil
}

// ownDebitNote loads a debit note on an invoice of the company.
func (s *Service) ownDebitNote(ctx context.Context, companyID, id int64) (*APDebitNote, APInvoice, error) {
	note, err := s.repo.GetAPDebitNote(ctx, id)
	if err != nil {
		return nil, APInvoice{}, err
	}
	invoice, err := s.ownInvoice(ctx, companyID, note.APInvoiceID)
	if errors.Is(err, ErrInvoiceNotFound) {
		err = ErrDebitNoteNotFound
	}
	return note, invoice, err
}

func (s *Service) GetAPDebitNoteWithDetails(ctx context.Context, companyID, id int64) (*APDebitNoteWithDetails, error) {
	if _, _, err := s.ownDebitNote(ctx, companyID, id); err != nil {
		return nil, err
	}
	return s.repo.GetAPDebitNoteWithDetails(ctx, id)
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
	evt := procurement.DebitNotePostedEvent{ID: note.ID, Number: note.Number, SupplierID: note.SupplierID, APInvoiceID: invoice.ID, BaseAmount: value, BaseTax: taxValue, PostedAt: time.Now(), PostedBy: input.PostedBy}
	if invoice.GRNID != nil {
		evt.GRNID = *invoice.GRNID
	}
	if invoice.POID != nil {
		evt.POID = *invoice.POID
	}
	if note.GoodsReturnGRNID != nil {
		evt.GoodsReturnID = *note.GoodsReturnGRNID
	}
	if err := s.repo.PostAPDebitNote(ctx, note.ID, invoice.ID, input.PostedBy, note.Total, func(ctx context.Context, tx pgx.Tx) error {
		if s.integration == nil {
			return nil
		}
		return s.integration.HandleDebitNotePosted(ctx, tx, evt)
	}); err != nil {
		return err
	}
	if s.tax != nil {
		taxLater(ctx, "debit note", note.ID, s.tax.RecordAPDebitNote(ctx, note.ID, input.PostedBy))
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
	return s.repo.VoidAPDebitNote(ctx, note.ID, input.VoidedBy, input.VoidReason)
}
