package ar

import (
	"context"
	"errors"
	"fmt"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	shared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"

	"github.com/jackc/pgx/v5"
)

var (
	ErrCreditNoteNotFound   = errors.New("ar: credit note not found")
	ErrReturnNotFound       = errors.New("ar: return delivery order not found")
	ErrCreditExceedsBalance = errors.New("ar: credit note exceeds invoice balance")
	// ErrCreditNoteExists is returned when a live (not VOID) credit note
	// already exists for the return delivery order.
	ErrCreditNoteExists = errors.New("ar: a credit note already exists for this return")
	// ErrReturnNotConfirmed is returned when a credit note is raised from a
	// return delivery order that is not CONFIRMED when its row is locked.
	// It is an ErrInvalidStatus.
	ErrReturnNotConfirmed = fmt.Errorf("%w: return is not confirmed", ErrInvalidStatus)
	// ErrNothingToCredit is returned for goods that are worth less than a cent beside what is credited already.
	ErrNothingToCredit = errors.New("ar: credit note total must be positive")
)

func init() {
	shared.RegisterUserSafeMessage(ErrNothingToCredit, "Nota kredit ini tidak bernilai: bersama yang sudah dikreditkan, barang ini tidak sampai satu sen lagi / This credit note is worth nothing: with what is credited already, these goods do not come to another cent")
	shared.RegisterUserSafeMessage(ErrCreditNoteExists, "A credit note already exists for this return.")
}

type CreditNoteRepositoryPort interface {
	CreateARCreditNote(ctx context.Context, input CreateARCreditNoteInput) (*ARCreditNote, error)
	CreditNoteCompanyID(ctx context.Context, id int64) (int64, error)
	GetARCreditNote(ctx context.Context, companyID, id int64) (*ARCreditNote, error)
	GetARCreditNoteWithDetails(ctx context.Context, companyID, id int64) (*ARCreditNoteWithDetails, error)
	ListARCreditNotes(ctx context.Context, req ListARCreditNotesRequest) ([]ARCreditNote, error)
	// PostARCreditNote posts the note against what is open on the invoice, and
	// then runs journal on the same transaction.
	PostARCreditNote(ctx context.Context, id, invoiceID, postedBy int64, amount float64, free Freer, journal func(context.Context, pgx.Tx) error) error
	VoidARCreditNote(ctx context.Context, companyID, id, voidedBy int64, reason string) error
	GenerateCreditNoteNumber(ctx context.Context, companyID int64) (string, error)
	GetInvoiceCreditAvailable(ctx context.Context, companyID, invoiceID int64) (float64, error)
}

type ReturnDeliveryServicePort interface {
	// GetReturnForCreditNote returns ErrReturnNotFound unless the company has the return.
	GetReturnForCreditNote(ctx context.Context, companyID, id int64) (*ReturnDeliveryInfo, error)
}

type ReturnDeliveryInfo struct {
	ID                      int64
	CompanyID               int64
	OriginalDeliveryOrderID int64
	CustomerID              int64
	Status                  string
	Lines                   []ReturnDeliveryLineInfo
}

type ReturnDeliveryLineInfo struct {
	ID                  int64
	DeliveryOrderLineID int64
	ProductID           int64
	Quantity            float64
	Written             units.Written
}

// creditNoteForCompany is the company gate of every by-id credit-note
// operation: ErrCreditNoteNotFound unless the note exists and its customer
// belongs to companyID. Database errors are returned as they are.
func (s *Service) creditNoteForCompany(ctx context.Context, companyID, id int64) error {
	if companyID <= 0 || id <= 0 {
		return ErrCreditNoteNotFound
	}
	owner, err := s.creditNotes.CreditNoteCompanyID(ctx, id)
	if err != nil {
		return err
	}
	if owner != companyID {
		return ErrCreditNoteNotFound
	}
	return nil
}

// creditedIn is what went back as it was written, at the price that the invoice has for that unit.
func creditedIn(w units.Written, billed ARInvoiceLine) units.Written {
	switch {
	case w.Base():
	case w.ID == billed.Written.ID:
		w.Price = billed.Written.Price
	default:
		w.Price = w.PriceFrom(billed.Written.Unit, fx.Exact(billed.Billed().Price), 4).Float64()
	}
	return w
}

func (s *Service) SetReturnDeliveryService(delivery ReturnDeliveryServicePort) {
	s.returnDelivery = delivery
}

func (s *Service) CreateARCreditNoteFromReturn(ctx context.Context, companyID int64, input CreateARCreditNoteFromReturnInput) (*ARCreditNote, error) {
	if s.creditNotes == nil || s.returnDelivery == nil {
		return nil, errors.New("ar: credit note service not configured")
	}

	if companyID <= 0 {
		return nil, ErrReturnNotFound
	}
	returned, err := s.returnDelivery.GetReturnForCreditNote(ctx, companyID, input.ReturnDeliveryOrderID)
	if err != nil {
		return nil, err
	}
	// Friendly early refusal only: CreateARCreditNote re-checks the status
	// under the return's row lock (ErrReturnNotConfirmed).
	if returned.Status != "CONFIRMED" {
		return nil, errors.New("ar: return delivery order must be confirmed")
	}

	invoice, err := s.repo.GetARInvoiceByDelivery(ctx, companyID, returned.OriginalDeliveryOrderID)
	if err != nil {
		return nil, err
	}
	if err := s.invoiceForCompany(ctx, companyID, invoice.ID); err != nil {
		return nil, err
	}
	if invoice.CustomerID != returned.CustomerID {
		return nil, errors.New("ar: return customer does not match invoice customer")
	}

	details, err := s.repo.GetARInvoiceWithDetails(ctx, companyID, invoice.ID)
	if err != nil {
		return nil, err
	}
	invoiceLines := make(map[int64]ARInvoiceLine, len(details.Lines))
	for _, line := range details.Lines {
		invoiceLines[line.DeliveryOrderLineID] = line
	}

	lines := make([]CreateARCreditNoteLineInput, 0, len(returned.Lines))
	for _, returnedLine := range returned.Lines {
		invoiceLine, ok := invoiceLines[returnedLine.DeliveryOrderLineID]
		if !ok || invoiceLine.ProductID != returnedLine.ProductID {
			return nil, fmt.Errorf("ar: returned delivery line %d is not invoiced", returnedLine.DeliveryOrderLineID)
		}
		if returnedLine.Quantity > invoiceLine.Quantity {
			return nil, errors.New("ar: returned quantity exceeds invoiced quantity")
		}
		lines = append(lines, CreateARCreditNoteLineInput{
			ARInvoiceLineID:           invoiceLine.ID,
			ReturnDeliveryOrderLineID: returnedLine.ID,
			ProductID:                 returnedLine.ProductID,
			Description:               invoiceLine.Description,
			Quantity:                  returnedLine.Quantity,
			UnitPrice:                 invoiceLine.UnitPrice,
			DiscountPct:               invoiceLine.DiscountPct,
			Written:                   creditedIn(returnedLine.Written, invoiceLine),
			TaxPct:                    invoiceLine.TaxPct,
		})
	}

	number, err := s.creditNotes.GenerateCreditNoteNumber(ctx, companyID)
	if err != nil {
		return nil, err
	}
	return s.creditNotes.CreateARCreditNote(ctx, CreateARCreditNoteInput{
		CustomerID:            invoice.CustomerID,
		ARInvoiceID:           invoice.ID,
		ReturnDeliveryOrderID: returned.ID,
		Number:                number,
		Currency:              invoice.Currency,
		Reason:                input.Reason,
		CreatedBy:             input.CreatedBy,
		Lines:                 lines,
	})
}

func (s *Service) GetARCreditNoteWithDetails(ctx context.Context, companyID, id int64) (*ARCreditNoteWithDetails, error) {
	if s.creditNotes == nil {
		return nil, errors.New("ar: credit note service not configured")
	}
	if err := s.creditNoteForCompany(ctx, companyID, id); err != nil {
		return nil, err
	}
	return s.creditNotes.GetARCreditNoteWithDetails(ctx, companyID, id)
}

func (s *Service) ListARCreditNotes(ctx context.Context, companyID int64, req ListARCreditNotesRequest) ([]ARCreditNote, error) {
	if s.creditNotes == nil {
		return nil, errors.New("ar: credit note service not configured")
	}
	if companyID <= 0 {
		return nil, nil
	}
	req.CompanyID = companyID
	if req.Limit == 0 {
		req.Limit = 50
	}
	return s.creditNotes.ListARCreditNotes(ctx, req)
}

func (s *Service) PostARCreditNote(ctx context.Context, companyID int64, input PostARCreditNoteInput) error {
	if s.creditNotes == nil {
		return errors.New("ar: credit note service not configured")
	}
	if err := s.creditNoteForCompany(ctx, companyID, input.CreditNoteID); err != nil {
		return err
	}
	creditNote, err := s.creditNotes.GetARCreditNote(ctx, companyID, input.CreditNoteID)
	if err != nil {
		return err
	}
	if creditNote == nil {
		return ErrCreditNoteNotFound
	}
	if creditNote.Status == ARCreditNoteStatusPosted {
		return nil
	}
	if creditNote.Status != ARCreditNoteStatusDraft {
		return ErrInvalidStatus
	}

	if err := s.invoiceForCompany(ctx, companyID, creditNote.ARInvoiceID); err != nil {
		return err
	}
	invoice, err := s.repo.GetARInvoice(ctx, companyID, creditNote.ARInvoiceID)
	if err != nil {
		return err
	}
	if invoice.Status != ARStatusPosted && invoice.Status != ARStatusPaid {
		return ErrInvalidStatus
	}
	available, err := s.creditNotes.GetInvoiceCreditAvailable(ctx, companyID, invoice.ID)
	if err != nil {
		return err
	}
	if creditNote.Total > available && s.free == nil {
		return ErrCreditExceedsBalance
	}
	posted := *creditNote
	posted.Status, posted.PostedBy = ARCreditNoteStatusPosted, &input.PostedBy
	if err := s.creditNotes.PostARCreditNote(ctx, creditNote.ID, invoice.ID, input.PostedBy, creditNote.Total, s.free, func(ctx context.Context, tx pgx.Tx) error {
		if s.accounting == nil {
			return nil
		}
		return s.accounting.CreateARCreditNoteJournalTx(ctx, tx, &posted, invoice)
	}); err != nil {
		return err
	}
	if s.tax != nil && creditNote.AccountID == 0 { // the tax of an invoice from the old books is corrected there
		taxLater(ctx, "credit note", creditNote.ID, s.tax.RecordARCreditNote(ctx, companyID, creditNote.ID, input.PostedBy))
	}
	return nil
}

func (s *Service) VoidARCreditNote(ctx context.Context, companyID int64, input VoidARCreditNoteInput) error {
	if s.creditNotes == nil {
		return errors.New("ar: credit note service not configured")
	}
	if err := s.creditNoteForCompany(ctx, companyID, input.CreditNoteID); err != nil {
		return err
	}
	creditNote, err := s.creditNotes.GetARCreditNote(ctx, companyID, input.CreditNoteID)
	if err != nil {
		return err
	}
	if creditNote == nil {
		return ErrCreditNoteNotFound
	}
	if creditNote.Status != ARCreditNoteStatusDraft {
		return ErrInvalidStatus
	}
	if input.VoidReason == "" {
		return ErrVoidReasonRequired
	}
	return s.creditNotes.VoidARCreditNote(ctx, companyID, creditNote.ID, input.VoidedBy, input.VoidReason)
}
