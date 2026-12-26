package ar

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type creditNoteMemoryRepo struct {
	*memoryARRepo
	notes     map[int64]*ARCreditNote
	lines     map[int64][]ARCreditNoteLine
	available float64
	nextID    int64
}

func newCreditNoteMemoryRepo() *creditNoteMemoryRepo {
	return &creditNoteMemoryRepo{memoryARRepo: newMemoryARRepo(), notes: make(map[int64]*ARCreditNote), lines: make(map[int64][]ARCreditNoteLine)}
}

func (r *creditNoteMemoryRepo) CreateARCreditNote(_ context.Context, input CreateARCreditNoteInput) (*ARCreditNote, error) {
	r.nextID++
	note := &ARCreditNote{ID: r.nextID, Number: input.Number, CustomerID: input.CustomerID, ARInvoiceID: input.ARInvoiceID, ReturnDeliveryOrderID: input.ReturnDeliveryOrderID, Currency: input.Currency, Reason: input.Reason, Status: ARCreditNoteStatusDraft, CreatedBy: input.CreatedBy}
	for i, inputLine := range input.Lines {
		subtotal := inputLine.Quantity * inputLine.UnitPrice * (1 - inputLine.DiscountPct/100)
		tax := subtotal * inputLine.TaxPct / 100
		line := ARCreditNoteLine{ID: int64(i + 1), ARCreditNoteID: note.ID, ARInvoiceLineID: inputLine.ARInvoiceLineID, ReturnDeliveryOrderLineID: inputLine.ReturnDeliveryOrderLineID, ProductID: inputLine.ProductID, Description: inputLine.Description, Quantity: inputLine.Quantity, UnitPrice: inputLine.UnitPrice, DiscountPct: inputLine.DiscountPct, TaxPct: inputLine.TaxPct, Subtotal: subtotal, TaxAmount: tax, Total: subtotal + tax}
		r.lines[note.ID] = append(r.lines[note.ID], line)
		note.Subtotal += subtotal
		note.TaxAmount += tax
		note.Total += subtotal + tax
	}
	r.notes[note.ID] = note
	return note, nil
}

func (r *creditNoteMemoryRepo) CreditNoteCompanyID(_ context.Context, id int64) (int64, error) {
	note, ok := r.notes[id]
	if !ok {
		return 0, ErrCreditNoteNotFound
	}
	return r.companyOf(note.CustomerID), nil
}

func (r *creditNoteMemoryRepo) GetARCreditNote(_ context.Context, companyID, id int64) (*ARCreditNote, error) {
	if note, ok := r.notes[id]; !ok || r.companyOf(note.CustomerID) != companyID {
		return nil, ErrCreditNoteNotFound
	}
	return r.notes[id], nil
}

func (r *creditNoteMemoryRepo) GetARCreditNoteWithDetails(_ context.Context, _, id int64) (*ARCreditNoteWithDetails, error) {
	return &ARCreditNoteWithDetails{ARCreditNote: *r.notes[id], Lines: r.lines[id]}, nil
}

func (r *creditNoteMemoryRepo) ListARCreditNotes(_ context.Context, req ListARCreditNotesRequest) ([]ARCreditNote, error) {
	r.listCompanies = append(r.listCompanies, req.CompanyID)
	var notes []ARCreditNote
	for _, note := range r.notes {
		if r.companyOf(note.CustomerID) != req.CompanyID {
			continue
		}
		notes = append(notes, *note)
	}
	return notes, nil
}

func (r *creditNoteMemoryRepo) PostARCreditNote(ctx context.Context, id, _ int64, postedBy int64, amount float64, _ Freer, journal func(context.Context, pgx.Tx) error) error {
	note := r.notes[id]
	note.Status = ARCreditNoteStatusPosted
	note.PostedBy = &postedBy
	r.available -= amount
	return journal(ctx, nil)
}

func (r *creditNoteMemoryRepo) VoidARCreditNote(_ context.Context, _, id, voidedBy int64, reason string) error {
	note := r.notes[id]
	note.Status = ARCreditNoteStatusVoid
	note.VoidedBy = &voidedBy
	note.VoidReason = reason
	return nil
}

func (r *creditNoteMemoryRepo) GenerateCreditNoteNumber(context.Context, int64) (string, error) {
	return "CN-TEST-001", nil
}

func (r *creditNoteMemoryRepo) GetInvoiceCreditAvailable(context.Context, int64, int64) (float64, error) {
	return r.available, nil
}

type returnDeliveryFake struct{ info ReturnDeliveryInfo }

func (f returnDeliveryFake) GetReturnForCreditNote(_ context.Context, companyID, _ int64) (*ReturnDeliveryInfo, error) {
	info := f.info
	if info.CompanyID != companyID {
		return nil, ErrReturnNotFound
	}
	return &info, nil
}

type accountingFake struct {
	quietLedger
	creditNotes []ARCreditNote
}

func (f *accountingFake) CreateARCreditNoteJournalTx(_ context.Context, _ pgx.Tx, note *ARCreditNote, _ *ARInvoice) error {
	f.creditNotes = append(f.creditNotes, *note)
	return nil
}

type taxFake struct {
	creditNotes int
}

func (f *taxFake) RecordARInvoice(context.Context, int64, int64, int64) error          { return nil }
func (f *taxFake) RecordARPayment(context.Context, int64, int64) error                 { return nil }
func (f *taxFake) CancelARInvoice(context.Context, pgx.Tx, int64, int64, string) error { return nil }
func (f *taxFake) RecordARCreditNote(context.Context, int64, int64, int64) error {
	f.creditNotes++
	return nil
}

func TestCreateAndPostCreditNoteFromConfirmedReturn(t *testing.T) {
	ctx := context.Background()
	repo := newCreditNoteMemoryRepo()
	repo.available = 1100
	service := NewService(repo)
	invoice, err := service.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 7, DeliveryOrderID: 55, Number: "INV-55", Currency: "IDR", Subtotal: 1000, TaxAmount: 100, Total: 1100, Lines: []CreateARInvoiceLineInput{{DeliveryOrderLineID: 77, ProductID: 9, Description: "Returned item", Quantity: 10, UnitPrice: 100, TaxPct: 10}}})
	require.NoError(t, err)
	repo.invoiceLines[invoice.ID][0].DeliveryOrderLineID = 77
	require.NoError(t, repo.PostARInvoiceWithValuation(ctx, invoice.ID, 3, ARInvoiceValuation{}))

	service.SetReturnDeliveryService(returnDeliveryFake{info: ReturnDeliveryInfo{ID: 5, CompanyID: testCompanyID, OriginalDeliveryOrderID: 55, CustomerID: 7, Status: "CONFIRMED", Lines: []ReturnDeliveryLineInfo{{ID: 8, DeliveryOrderLineID: 77, ProductID: 9, Quantity: 2}}}})
	ledger := &accountingFake{}
	service.SetAccountingService(ledger)

	note, err := service.CreateARCreditNoteFromReturn(ctx, testCompanyID, CreateARCreditNoteFromReturnInput{ReturnDeliveryOrderID: 5, Reason: "Damaged", CreatedBy: 4})
	require.NoError(t, err)
	require.Equal(t, 220.0, note.Total)
	require.NoError(t, service.PostARCreditNote(ctx, testCompanyID, PostARCreditNoteInput{CreditNoteID: note.ID, PostedBy: 4}))
	require.Equal(t, ARCreditNoteStatusPosted, note.Status)
	require.Equal(t, 880.0, repo.available)
	require.Len(t, ledger.creditNotes, 1)
	require.Equal(t, 220.0, ledger.creditNotes[0].Total)

	require.NoError(t, service.PostARCreditNote(ctx, testCompanyID, PostARCreditNoteInput{CreditNoteID: note.ID, PostedBy: 4}))
	require.Len(t, ledger.creditNotes, 1, "an already-posted credit note must not create another journal")
}

func TestPostCreditNoteRejectsAmountAboveRemainingCredit(t *testing.T) {
	ctx := context.Background()
	repo := newCreditNoteMemoryRepo()
	repo.available = 100
	repo.invoices[1] = &ARInvoice{ID: 1, Status: ARStatusPosted}
	repo.notes[1] = &ARCreditNote{ID: 1, CustomerID: 7, ARInvoiceID: 1, Total: 120, Status: ARCreditNoteStatusDraft}
	service := NewService(repo)

	err := service.PostARCreditNote(ctx, testCompanyID, PostARCreditNoteInput{CreditNoteID: 1, PostedBy: 4})
	require.ErrorIs(t, err, ErrCreditExceedsBalance)
	require.Equal(t, ARCreditNoteStatusDraft, repo.notes[1].Status)
}

func TestVoidCreditNoteRequiresReasonAndDraftStatus(t *testing.T) {
	ctx := context.Background()
	repo := newCreditNoteMemoryRepo()
	repo.notes[1] = &ARCreditNote{ID: 1, CustomerID: 7, ARInvoiceID: 1, Status: ARCreditNoteStatusDraft}
	service := NewService(repo)

	err := service.VoidARCreditNote(ctx, testCompanyID, VoidARCreditNoteInput{CreditNoteID: 1, VoidedBy: 9})
	require.ErrorContains(t, err, "void reason required")

	err = service.VoidARCreditNote(ctx, testCompanyID, VoidARCreditNoteInput{CreditNoteID: 1, VoidedBy: 9, VoidReason: "duplicate"})
	require.NoError(t, err)
	require.Equal(t, ARCreditNoteStatusVoid, repo.notes[1].Status)
}

func TestPostCreditNoteIsIdempotentAndDoesNotDuplicateTaxCapture(t *testing.T) {
	ctx := context.Background()
	repo := newCreditNoteMemoryRepo()
	repo.available = 500
	repo.invoices[1] = &ARInvoice{ID: 1, Status: ARStatusPosted}
	repo.notes[1] = &ARCreditNote{ID: 1, CustomerID: 7, ARInvoiceID: 1, Total: 120, Status: ARCreditNoteStatusDraft}
	service := NewService(repo)
	tax := &taxFake{}
	service.SetTaxService(tax)

	require.NoError(t, service.PostARCreditNote(ctx, testCompanyID, PostARCreditNoteInput{CreditNoteID: 1, PostedBy: 4}))
	require.NoError(t, service.PostARCreditNote(ctx, testCompanyID, PostARCreditNoteInput{CreditNoteID: 1, PostedBy: 4}))
	require.Equal(t, 1, tax.creditNotes)
	require.Equal(t, ARCreditNoteStatusPosted, repo.notes[1].Status)
	require.Equal(t, 380.0, repo.available)
}

// Company scoping of the credit-note service. Company 1 owns customer 5,
// company 2 owns customer 6. Note 1 (DRAFT, customer 5, invoice 1) is
// company 1's; note 2 (DRAFT, customer 6, invoice 2) is company 2's.
func scopedCreditNoteRepo() (*creditNoteMemoryRepo, *Service, *accountingFake, *taxFake) {
	repo := newCreditNoteMemoryRepo()
	repo.customerCompany = map[int64]int64{5: 1, 6: 2}
	repo.available = 1000
	repo.invoices[1] = &ARInvoice{ID: 1, CustomerID: 5, Status: ARStatusPosted}
	repo.invoices[2] = &ARInvoice{ID: 2, CustomerID: 6, Status: ARStatusPosted}
	repo.notes[1] = &ARCreditNote{ID: 1, Number: "CN-A", CustomerID: 5, ARInvoiceID: 1, Total: 100, Status: ARCreditNoteStatusDraft}
	repo.notes[2] = &ARCreditNote{ID: 2, Number: "CN-B", CustomerID: 6, ARInvoiceID: 2, Total: 100, Status: ARCreditNoteStatusDraft}
	service := NewService(repo)
	ledger := &accountingFake{}
	tax := &taxFake{}
	service.SetAccountingService(ledger)
	service.SetTaxService(tax)
	return repo, service, ledger, tax
}

func TestCreditNoteServiceRefusesOtherCompany(t *testing.T) {
	ctx := context.Background()
	for _, company := range []int64{2, 0, -1} {
		repo, service, ledger, tax := scopedCreditNoteRepo()

		_, err := service.GetARCreditNoteWithDetails(ctx, company, 1)
		require.ErrorIs(t, err, ErrCreditNoteNotFound, "company %d", company)

		err = service.PostARCreditNote(ctx, company, PostARCreditNoteInput{CreditNoteID: 1, PostedBy: 4})
		require.ErrorIs(t, err, ErrCreditNoteNotFound, "company %d", company)
		require.Equal(t, ARCreditNoteStatusDraft, repo.notes[1].Status, "the foreign note must stay DRAFT")
		require.Equal(t, 1000.0, repo.available, "no credit may be consumed")
		require.Empty(t, ledger.creditNotes, "no journal may be written")
		require.Zero(t, tax.creditNotes)

		err = service.VoidARCreditNote(ctx, company, VoidARCreditNoteInput{CreditNoteID: 1, VoidedBy: 4, VoidReason: "not ours"})
		require.ErrorIs(t, err, ErrCreditNoteNotFound, "company %d", company)
		require.Equal(t, ARCreditNoteStatusDraft, repo.notes[1].Status, "the foreign note must not be voided")
	}
}

func TestCreditNoteServiceActsOnOwnCompanyNotes(t *testing.T) {
	ctx := context.Background()
	repo, service, ledger, _ := scopedCreditNoteRepo()

	detail, err := service.GetARCreditNoteWithDetails(ctx, 2, 2)
	require.NoError(t, err)
	require.Equal(t, "CN-B", detail.Number)
	require.NoError(t, service.PostARCreditNote(ctx, 2, PostARCreditNoteInput{CreditNoteID: 2, PostedBy: 4}))
	require.Equal(t, ARCreditNoteStatusPosted, repo.notes[2].Status)
	require.Len(t, ledger.creditNotes, 1)

	require.NoError(t, service.VoidARCreditNote(ctx, 1, VoidARCreditNoteInput{CreditNoteID: 1, VoidedBy: 4, VoidReason: "duplicate"}))
	require.Equal(t, ARCreditNoteStatusVoid, repo.notes[1].Status)
}

// A credit note whose invoice belongs to another company than the note's
// customer (inconsistent data) must still not be posted: the invoice read
// is gated by the company too.
func TestPostCreditNoteRefusesInvoiceOfOtherCompany(t *testing.T) {
	ctx := context.Background()
	repo, service, ledger, _ := scopedCreditNoteRepo()
	repo.notes[1].ARInvoiceID = 2 // company 2's invoice on company 1's note

	err := service.PostARCreditNote(ctx, 1, PostARCreditNoteInput{CreditNoteID: 1, PostedBy: 4})
	require.ErrorIs(t, err, ErrInvoiceNotFound)
	require.Equal(t, ARCreditNoteStatusDraft, repo.notes[1].Status)
	require.Equal(t, 1000.0, repo.available)
	require.Empty(t, ledger.creditNotes)
}

func TestListCreditNotesFiltersByCompany(t *testing.T) {
	ctx := context.Background()
	repo, service, _, _ := scopedCreditNoteRepo()

	notes, err := service.ListARCreditNotes(ctx, 2, ListARCreditNotesRequest{})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	require.Equal(t, "CN-B", notes[0].Number)
	require.Equal(t, []int64{2}, repo.listCompanies, "the session company must reach the repository")

	notes, err = service.ListARCreditNotes(ctx, 0, ListARCreditNotesRequest{})
	require.NoError(t, err)
	require.Empty(t, notes)
	require.Equal(t, []int64{2}, repo.listCompanies, "no query without a company")
}

func TestCreateCreditNoteFromReturnRequiresCompanyOwnership(t *testing.T) {
	ctx := context.Background()
	newEnv := func(returnCompany, invoiceCustomer int64) (*creditNoteMemoryRepo, *Service) {
		repo := newCreditNoteMemoryRepo()
		repo.customerCompany = map[int64]int64{5: 1, 6: 2}
		repo.invoices[1] = &ARInvoice{ID: 1, CustomerID: invoiceCustomer, DeliveryOrderID: 55, Currency: "IDR", Status: ARStatusPosted}
		repo.invoiceLines[1] = []ARInvoiceLine{{ID: 1, ARInvoiceID: 1, DeliveryOrderLineID: 77, ProductID: 9, Quantity: 10, UnitPrice: 100}}
		service := NewService(repo)
		service.SetReturnDeliveryService(returnDeliveryFake{info: ReturnDeliveryInfo{
			ID: 5, CompanyID: returnCompany, OriginalDeliveryOrderID: 55, CustomerID: invoiceCustomer, Status: "CONFIRMED",
			Lines: []ReturnDeliveryLineInfo{{ID: 8, DeliveryOrderLineID: 77, ProductID: 9, Quantity: 2}},
		}})
		return repo, service
	}
	in := CreateARCreditNoteFromReturnInput{ReturnDeliveryOrderID: 5, Reason: "Damaged", CreatedBy: 4}

	t.Run("return of another company", func(t *testing.T) {
		repo, service := newEnv(1, 5)
		_, err := service.CreateARCreditNoteFromReturn(ctx, 2, in)
		require.Error(t, err)
		require.Empty(t, repo.notes, "no credit note may be created")
	})
	t.Run("no company", func(t *testing.T) {
		repo, service := newEnv(1, 5)
		_, err := service.CreateARCreditNoteFromReturn(ctx, 0, in)
		require.Error(t, err)
		require.Empty(t, repo.notes)
	})
	t.Run("invoice of another company behind the return", func(t *testing.T) {
		// The return claims company 1 but the delivery's invoice belongs to
		// company 2's customer: the invoice read is gated as well.
		repo, service := newEnv(1, 6)
		_, err := service.CreateARCreditNoteFromReturn(ctx, 1, in)
		require.ErrorIs(t, err, ErrInvoiceNotFound)
		require.Empty(t, repo.notes)
	})
	t.Run("own return and invoice", func(t *testing.T) {
		repo, service := newEnv(1, 5)
		note, err := service.CreateARCreditNoteFromReturn(ctx, 1, in)
		require.NoError(t, err)
		require.Equal(t, 200.0, note.Total)
		require.Len(t, repo.notes, 1)
	})
}
