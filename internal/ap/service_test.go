package ap

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

type memoryAPRepo struct {
	invoices     map[int64]APInvoice
	lines        map[int64][]APInvoiceLine
	facts        map[int64]map[int64]OrderFact // by order and its line
	payments     map[int64]APPayment
	allocations  map[int64][]APPaymentAllocation
	debitNotes   map[int64]*APDebitNote
	debitLines   map[int64][]APDebitNoteLine
	debitAmounts map[int64]float64
	nextID       int64
	nextLineID   int64
	nextPayID    int64
	nextAllocID  int64
	numberCursor int64
}

// testCompany owns the documents of these tests.
var testCompany int64 = 1

type memoryAPTx struct {
	repo *memoryAPRepo
}

type taxPortFake struct{ debitNoteCalls int }

func (*taxPortFake) RecordAPInvoice(context.Context, int64, int64, int64) error { return nil }
func (f *taxPortFake) RecordAPDebitNote(context.Context, int64, int64, int64) error {
	f.debitNoteCalls++
	return nil
}
func (*taxPortFake) Deduct(context.Context, pgx.Tx, tax.SupplierPayment) (tax.Deduction, error) {
	return tax.Deduction{}, nil
}
func (*taxPortFake) DeductWithInvoice(context.Context, pgx.Tx, int64) (tax.Deduction, error) {
	return tax.Deduction{}, nil
}

func (*taxPortFake) GiveBack(context.Context, pgx.Tx, int64, int64, int64, fx.Decimal, fx.Decimal, time.Time) (int64, fx.Decimal, error) {
	return 0, fx.Decimal{}, nil
}

func (*taxPortFake) RecordDeduction(context.Context, pgx.Tx, tax.Deduction, int64, int64, time.Time) (int64, error) {
	return 0, nil
}
func (*taxPortFake) CancelAPInvoice(context.Context, pgx.Tx, int64, int64, string) error { return nil }

func newMemoryAPRepo() *memoryAPRepo {
	return &memoryAPRepo{
		invoices:     make(map[int64]APInvoice),
		lines:        make(map[int64][]APInvoiceLine),
		payments:     make(map[int64]APPayment),
		allocations:  make(map[int64][]APPaymentAllocation),
		debitNotes:   make(map[int64]*APDebitNote),
		debitLines:   make(map[int64][]APDebitNoteLine),
		debitAmounts: make(map[int64]float64),
	}
}

func (r *memoryAPRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	return fn(ctx, &memoryAPTx{repo: r})
}

func (r *memoryAPRepo) CompanyOfAPInvoice(_ context.Context, id int64) (int64, error) {
	inv, ok := r.invoices[id]
	if !ok || inv.CompanyID == nil {
		return 0, ErrInvoiceNotFound
	}
	return *inv.CompanyID, nil
}

func (r *memoryAPRepo) GetAPInvoice(ctx context.Context, companyID, id int64) (APInvoice, error) {
	inv, ok := r.invoices[id]
	if !ok || inv.CompanyID == nil || *inv.CompanyID != companyID {
		return APInvoice{}, ErrInvoiceNotFound
	}
	return inv, nil
}

func (r *memoryAPRepo) GetAPInvoiceWithDetails(ctx context.Context, companyID, id int64) (APInvoiceWithDetails, error) {
	inv, err := r.GetAPInvoice(ctx, companyID, id)
	if err != nil {
		return APInvoiceWithDetails{}, err
	}
	lines := append([]APInvoiceLine(nil), r.lines[id]...)
	allocs := r.allocations[id]
	var payments []APPaymentSummary
	var paid float64
	for _, alloc := range allocs {
		pay := r.payments[alloc.APPaymentID]
		payments = append(payments, APPaymentSummary{
			ID:              pay.ID,
			Number:          pay.Number,
			Amount:          pay.Amount,
			AllocatedAmount: alloc.Amount,
			PaidAt:          pay.PaidAt,
			Method:          pay.Method,
			Note:            pay.Note,
		})
		paid += alloc.Amount
	}
	return APInvoiceWithDetails{
		APInvoice:  inv,
		Lines:      lines,
		Payments:   payments,
		PaidAmount: paid,
		Balance:    inv.Total - paid,
	}, nil
}

func (m *memoryAPRepo) CheckDuplicateInvoice(ctx context.Context, companyID, supplierID int64, docNumber string) (bool, error) {
	for _, inv := range m.invoices {
		if inv.SupplierID == supplierID && inv.SupplierDocumentNumber != nil && *inv.SupplierDocumentNumber == docNumber {
			return true, nil
		}
	}
	return false, nil
}

func (m *memoryAPRepo) GetActiveMatchingPolicy(ctx context.Context, companyID, supplierID, categoryID *int64) (*MatchingPolicy, error) {
	return &MatchingPolicy{ID: 1, Name: "Global", RequireReceipt: true, AutoPost: true}, nil
}

// OrderFacts are those that a test has set: everything came and nothing was billed.
func (m *memoryAPRepo) BilledUnits(context.Context, int64, int64) (map[int64]LineUnits, error) {
	return nil, nil
}

func (m *memoryAPRepo) OrderFacts(_ context.Context, poID int64) (map[int64]OrderFact, error) {
	return m.facts[poID], nil
}

func (m *memoryAPRepo) ListMatchingPolicies(context.Context, int64) ([]MatchingPolicy, error) {
	return nil, nil
}
func (m *memoryAPRepo) SuppliersOf(context.Context, int64) ([]SupplierChoice, error) { return nil, nil }
func (m *memoryAPRepo) FilledInBy(context.Context, *int64, int64) ([]int64, error)   { return nil, nil }

// Standing is that of an invoice that agrees.
func (m *memoryAPRepo) Standing(_ context.Context, _, invoiceID int64) (*Standing, error) {
	return &Standing{Status: MatchExact, Automatic: true, Describes: true, Total: money(m.invoices[invoiceID].Total), Tax: money(m.invoices[invoiceID].TaxAmount)}, nil
}

func money(amount float64) fx.Decimal {
	d, err := fx.FromLegacyFloat(amount, 2)
	if err != nil {
		panic(err)
	}
	return d
}

func (m *memoryAPRepo) GetLatestMatchingRun(ctx context.Context, invoiceID int64) (*MatchingRun, error) {
	return &MatchingRun{Status: "MATCHED"}, nil
}

func (m *memoryAPRepo) GetAPException(ctx context.Context, id int64) (APException, error) {
	return APException{}, errors.New("not implemented")
}

func (m *memoryAPRepo) ListAPExceptions(ctx context.Context, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	return nil, nil
}

func (m *memoryAPRepo) AcquireProcessingLock(ctx context.Context, invoiceID int64) (func(), bool, error) {
	return func() {}, true, nil
}

func (m *memoryAPRepo) ExceptionExists(ctx context.Context, invoiceID int64, matchingRunID *int64, exceptionType string) (bool, error) {
	return false, nil
}

func (m *memoryAPRepo) GetAPExceptionForCompany(ctx context.Context, companyID, id int64) (APException, error) {
	return m.GetAPException(ctx, id)
}

func (m *memoryAPRepo) ListAPExceptionsForCompany(ctx context.Context, companyID int64, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	return m.ListAPExceptions(ctx, status, ownerID, invoiceID, limit, offset)
}

func (m *memoryAPRepo) ListAPExceptionResolutionEventsForCompany(ctx context.Context, companyID, exceptionID int64) ([]APExceptionResolutionEvent, error) {
	return nil, nil
}

func (r *memoryAPRepo) ListAPInvoices(ctx context.Context, req ListAPInvoicesRequest) ([]APInvoice, error) {
	var out []APInvoice
	for _, inv := range r.invoices {
		if inv.CompanyID == nil || *inv.CompanyID != req.CompanyID {
			continue
		}
		if req.Status != "" && inv.Status != req.Status {
			continue
		}
		if req.SupplierID != 0 && inv.SupplierID != req.SupplierID {
			continue
		}
		out = append(out, inv)
	}
	return out, nil
}

func (tx *memoryAPTx) HoldOrder(context.Context, int64, int64) error { return nil }

func (tx *memoryAPTx) HoldFreight(context.Context, int64, []int64) ([]FreightCharge, error) {
	return nil, nil
}

func (m *memoryAPRepo) FreightFacts(context.Context, int64, int64) (map[int64]OrderFact, error) {
	return nil, nil
}

func (tx *memoryAPTx) FactsOfOrder(ctx context.Context, poID int64) (map[int64]OrderFact, error) {
	return tx.repo.OrderFacts(ctx, poID)
}

func (tx *memoryAPTx) BilledByReceipt(_ context.Context, grnID int64) (bool, error) {
	for _, inv := range tx.repo.invoices {
		if inv.GRNID != nil && *inv.GRNID == grnID {
			return true, nil
		}
	}
	return false, nil
}

func (r *memoryAPRepo) ListAPPayments(ctx context.Context, companyID int64) ([]APPayment, error) {
	var out []APPayment
	for _, pay := range r.payments {
		out = append(out, pay)
	}
	return out, nil
}

func (r *memoryAPRepo) GetAPPaymentWithDetails(ctx context.Context, _, id int64) (APPaymentWithDetails, error) {
	pay, ok := r.payments[id]
	if !ok {
		return APPaymentWithDetails{}, ErrPaymentNotFound
	}
	var allocations []APPaymentAllocationDetail
	var totalAllocated float64
	for invoiceID, allocs := range r.allocations {
		inv, ok := r.invoices[invoiceID]
		if !ok {
			continue
		}
		for _, alloc := range allocs {
			if alloc.APPaymentID != id {
				continue
			}
			allocations = append(allocations, APPaymentAllocationDetail{
				ID:            alloc.ID,
				APPaymentID:   alloc.APPaymentID,
				APInvoiceID:   alloc.APInvoiceID,
				InvoiceNumber: inv.Number,
				POID:          inv.POID,
				InvoiceStatus: inv.Status,
				InvoiceTotal:  inv.Total,
				DueAt:         inv.DueAt,
				Amount:        alloc.Amount,
			})
			totalAllocated += alloc.Amount
		}
	}
	unallocated := pay.Amount - totalAllocated
	if unallocated < 0 {
		unallocated = 0
	}
	return APPaymentWithDetails{
		APPayment:      pay,
		Allocations:    allocations,
		TotalAllocated: totalAllocated,
		Unallocated:    unallocated,
		LedgerPosted:   false,
	}, nil
}

func (r *memoryAPRepo) Aging(context.Context, int64, time.Time) (aging.Buckets, error) {
	return aging.Buckets{}, nil
}

func (r *memoryAPRepo) CreateAPDebitNotesFromReturn(context.Context, CreateAPDebitNoteFromReturnInput) ([]APDebitNote, error) {
	return nil, errors.New("not implemented")
}

func (r *memoryAPRepo) GetAPDebitNote(ctx context.Context, companyID, id int64) (*APDebitNote, error) {
	note, ok := r.debitNotes[id]
	if !ok {
		return nil, ErrDebitNoteNotFound
	}
	return note, nil
}

func (r *memoryAPRepo) GetAPDebitNoteWithDetails(ctx context.Context, companyID, id int64) (*APDebitNoteWithDetails, error) {
	note, err := r.GetAPDebitNote(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	return &APDebitNoteWithDetails{APDebitNote: *note, Lines: r.debitLines[id]}, nil
}

func (r *memoryAPRepo) ListAPDebitNotes(ctx context.Context, req ListAPDebitNotesRequest) ([]APDebitNote, error) {
	notes := make([]APDebitNote, 0, len(r.debitNotes))
	for _, note := range r.debitNotes {
		if req.Status != "" && note.Status != req.Status {
			continue
		}
		if req.SupplierID != 0 && note.SupplierID != req.SupplierID {
			continue
		}
		if req.InvoiceID != 0 && note.APInvoiceID != req.InvoiceID {
			continue
		}
		notes = append(notes, *note)
	}
	return notes, nil
}

func (r *memoryAPRepo) PostAPDebitNote(ctx context.Context, companyID, id, invoiceID, postedBy int64, amount, _ float64, _ func(context.Context, pgx.Tx, fx.Decimal) error, _ Freer, journal func(context.Context, pgx.Tx) error) error {
	note, err := r.GetAPDebitNote(ctx, companyID, id)
	if err != nil {
		return err
	}
	company, err := r.CompanyOfAPInvoice(ctx, invoiceID)
	if err != nil {
		return err
	}
	invoice, err := r.GetAPInvoice(ctx, company, invoiceID)
	if err != nil {
		return err
	}
	if amount > invoice.Total-r.debitAmounts[invoiceID] {
		return ErrDebitExceedsBalance
	}
	note.Status = APDebitNoteStatusPosted
	note.PostedBy = &postedBy
	r.debitAmounts[invoiceID] += amount
	return journal(ctx, nil)
}

func (r *memoryAPRepo) VoidAPDebitNote(ctx context.Context, companyID, id, voidedBy int64, reason string) error {
	note, err := r.GetAPDebitNote(ctx, companyID, id)
	if err != nil {
		return err
	}
	note.Status = APDebitNoteStatusVoid
	note.VoidedBy = &voidedBy
	note.VoidReason = &reason
	return nil
}

func (tx *memoryAPTx) CreateAPInvoice(ctx context.Context, input CreateAPInvoiceInput) (int64, error) {
	tx.repo.nextID++
	id := tx.repo.nextID
	now := time.Now()
	inv := APInvoice{
		ID:         id,
		Number:     input.Number,
		CompanyID:  &input.CompanyID,
		SupplierID: input.SupplierID,
		GRNID:      input.GRNID,
		POID:       input.POID,
		Currency:   input.Currency,
		Subtotal:   input.Subtotal,
		TaxAmount:  input.TaxAmount,
		Total:      input.Total,
		Status:     APStatusDraft,
		DueAt:      input.DueDate,
		CreatedBy:  input.CreatedBy,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	tx.repo.invoices[id] = inv
	return id, nil
}

func (tx *memoryAPTx) CreateAPInvoiceLine(ctx context.Context, input CreateAPInvoiceLineInput, invoiceID int64) error {
	tx.repo.nextLineID++
	lineSubtotal := input.Quantity * input.UnitPrice * (1 - (input.DiscountPct / 100))
	lineTax := lineSubtotal * (input.TaxPct / 100)
	lineTotal := lineSubtotal + lineTax
	line := APInvoiceLine{
		ID:          tx.repo.nextLineID,
		APInvoiceID: invoiceID,
		GRNLineID:   input.GRNLineID,
		POLineID:    input.POLineID,
		ProductID:   input.ProductID,
		Description: input.Description,
		Quantity:    input.Quantity,
		UnitPrice:   input.UnitPrice,
		DiscountPct: input.DiscountPct,
		TaxPct:      input.TaxPct,
		Subtotal:    lineSubtotal,
		TaxAmount:   lineTax,
		Total:       lineTotal,
		CreatedAt:   time.Now(),
	}
	tx.repo.lines[invoiceID] = append(tx.repo.lines[invoiceID], line)
	return nil
}

func (tx *memoryAPTx) UpdateAPStatus(ctx context.Context, _, id int64, status APInvoiceStatus) error {
	inv, ok := tx.repo.invoices[id]
	if !ok {
		return ErrInvoiceNotFound
	}
	inv.Status = status
	inv.UpdatedAt = time.Now()
	tx.repo.invoices[id] = inv
	return nil
}

func (tx *memoryAPTx) PostAPInvoice(ctx context.Context, input PostAPInvoiceInput) error {
	inv, ok := tx.repo.invoices[input.InvoiceID]
	if !ok {
		return ErrInvoiceNotFound
	}
	now := time.Now()
	inv.Status = APStatusPosted
	inv.PostedAt = &now
	inv.PostedBy = &input.PostedBy
	inv.UpdatedAt = now
	tx.repo.invoices[input.InvoiceID] = inv
	return nil
}

func (tx *memoryAPTx) VoidAPInvoice(ctx context.Context, input VoidAPInvoiceInput) error {
	inv, ok := tx.repo.invoices[input.InvoiceID]
	if !ok {
		return ErrInvoiceNotFound
	}
	now := time.Now()
	inv.Status = APStatusVoid
	inv.VoidedAt = &now
	inv.VoidedBy = &input.VoidedBy
	inv.VoidReason = &input.VoidReason
	inv.UpdatedAt = now
	tx.repo.invoices[input.InvoiceID] = inv
	return nil
}

func (tx *memoryAPTx) PGXTx() pgx.Tx { return nil }

func (tx *memoryAPTx) LockInvoices(ctx context.Context, ids []int64) (map[int64]LockedInvoice, error) {
	locked := map[int64]LockedInvoice{}
	for _, id := range ids {
		company, _ := tx.repo.CompanyOfAPInvoice(ctx, id)
		detail, err := tx.repo.GetAPInvoiceWithDetails(ctx, company, id)
		if err != nil {
			continue
		}
		total, _ := fx.FromLegacyFloat(detail.Total, 2)
		balance, _ := fx.FromLegacyFloat(detail.Balance, 2)
		locked[id] = LockedInvoice{Status: detail.Status, Total: total, Balance: balance}
	}
	return locked, nil
}

func (tx *memoryAPTx) CreateAPPayment(ctx context.Context, input CreateAPPaymentInput) (int64, error) {
	tx.repo.nextPayID++
	id := tx.repo.nextPayID
	var apInvoiceID *int64
	if len(input.Allocations) > 0 {
		first := input.Allocations[0].APInvoiceID
		apInvoiceID = &first
	}
	payment := APPayment{
		ID:          id,
		Number:      input.Number,
		APInvoiceID: apInvoiceID,
		SupplierID:  input.SupplierID,
		Amount:      input.Amount,
		PaidAt:      input.PaidAt,
		Method:      input.Method,
		Note:        input.Note,
		CreatedBy:   input.CreatedBy,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	tx.repo.payments[id] = payment
	return id, nil
}

func (tx *memoryAPTx) CreatePaymentAllocation(ctx context.Context, input PaymentAllocationInput, paymentID int64) error {
	tx.repo.nextAllocID++
	alloc := APPaymentAllocation{
		ID:          tx.repo.nextAllocID,
		APPaymentID: paymentID,
		APInvoiceID: input.APInvoiceID,
		Amount:      input.Amount,
		CreatedAt:   time.Now(),
	}
	tx.repo.allocations[input.APInvoiceID] = append(tx.repo.allocations[input.APInvoiceID], alloc)
	return nil
}

func (tx *memoryAPTx) GenerateAPInvoiceNumber(ctx context.Context, _ int64) (string, error) {
	tx.repo.numberCursor++
	return "INV-TEST-" + time.Now().Format("20060102") + "-" + fmtInt(tx.repo.numberCursor), nil
}

func (t *memoryAPTx) GenerateAPPaymentNumber(ctx context.Context, _ int64) (string, error) {
	return fmt.Sprintf("PAY-%d", time.Now().UnixNano()), nil
}

func (t *memoryAPTx) CreateMatchingRun(ctx context.Context, run MatchingRun) (int64, error) {
	return 1, nil
}

func (t *memoryAPTx) CreateMatchingRunLine(ctx context.Context, line MatchingRunLine) error {
	return nil
}

func (t *memoryAPTx) CreateAPException(ctx context.Context, exc APException) (int64, error) {
	return 1, nil
}

func (t *memoryAPTx) UpdateAPExceptionStatus(ctx context.Context, id int64, status string, resolvedBy *int64) error {
	return nil
}

func (t *memoryAPTx) UpdateAPExceptionStatusForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy *int64) error {
	return nil
}

func (t *memoryAPTx) ResolveAPExceptionForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy int64, comment string) error {
	return nil
}

func (t *memoryAPTx) GetActiveMatchingPolicy(ctx context.Context) (MatchingPolicy, error) {
	return MatchingPolicy{}, nil
}

func (t *memoryAPTx) CloseSupersededExceptions(context.Context, int64, *int64) error { return nil }
func (t *memoryAPTx) HoldForPosting(ctx context.Context, companyID, invoiceID int64) (APInvoiceStatus, *Standing, error) {
	standing, err := t.repo.Standing(ctx, companyID, invoiceID)
	return t.repo.invoices[invoiceID].Status, standing, err
}
func (t *memoryAPTx) SaveBill(context.Context, BilledInvoice, int64, map[int64]amounts, amounts) error {
	return errors.New("not implemented")
}
func (t *memoryAPTx) CreateMatchingPolicy(context.Context, PolicyInput) (int64, error) {
	return 0, errors.New("not implemented")
}
func (t *memoryAPTx) EndMatchingPolicy(context.Context, int64, int64) (bool, error) {
	return false, errors.New("not implemented")
}

func TestService_CreateAPInvoice(t *testing.T) {
}

type stubProcRepo struct {
	grns     map[int64]procurement.GoodsReceipt
	grnLines map[int64][]procurement.GRNLine
	pos      map[int64]procurement.PurchaseOrder
	poLines  map[int64][]procurement.POLine
}

func newStubProcRepo() *stubProcRepo {
	return &stubProcRepo{
		grns:     make(map[int64]procurement.GoodsReceipt),
		grnLines: make(map[int64][]procurement.GRNLine),
		pos:      make(map[int64]procurement.PurchaseOrder),
		poLines:  make(map[int64][]procurement.POLine),
	}
}

func (s *stubProcRepo) WithTx(ctx context.Context, fn func(context.Context, procurement.TxRepository) error) error {
	return errors.New("not implemented")
}

func (s *stubProcRepo) GetPR(ctx context.Context, _, id int64) (procurement.PurchaseRequest, []procurement.PRLine, error) {
	return procurement.PurchaseRequest{}, nil, procurement.ErrNotFound
}

func (s *stubProcRepo) GetPO(ctx context.Context, companyID, id int64) (procurement.PurchaseOrder, []procurement.POLine, error) {
	po, ok := s.pos[id]
	if !ok || po.CompanyID != companyID {
		return procurement.PurchaseOrder{}, nil, procurement.ErrNotFound
	}
	return po, append([]procurement.POLine(nil), s.poLines[id]...), nil
}

func (s *stubProcRepo) CompanyOfOrder(_ context.Context, id int64) (int64, error) {
	return s.pos[id].CompanyID, nil
}

func (*stubProcRepo) GRNCurrencies(context.Context, int64, int64) (string, string, error) {
	return "IDR", "IDR", nil
}

func (s *stubProcRepo) GetGRN(ctx context.Context, companyID, id int64) (procurement.GoodsReceipt, []procurement.GRNLine, error) {
	grn, ok := s.grns[id]
	if !ok || grn.CompanyID != companyID {
		return procurement.GoodsReceipt{}, nil, procurement.ErrNotFound
	}
	return grn, append([]procurement.GRNLine(nil), s.grnLines[id]...), nil
}

func (s *stubProcRepo) ListPOs(ctx context.Context, limit, offset int, filters procurement.ListFilters) ([]procurement.POListItem, int, error) {
	return nil, 0, nil
}

func (s *stubProcRepo) ListGRNs(ctx context.Context, limit, offset int, filters procurement.ListFilters) ([]procurement.GRNListItem, int, error) {
	return nil, 0, nil
}

func (s *stubProcRepo) NextNumber(context.Context, shared.DocumentSeries, int64) (string, error) {
	return "TEST-1", nil
}

func (*stubProcRepo) BaseCurrency(context.Context, int64) (string, error) { return "IDR", nil }

func (s *stubProcRepo) POExistsByNumber(ctx context.Context, companyID int64, number string) (bool, error) {
	return false, nil
}

func TestCreateAPInvoiceFromGRN(t *testing.T) {
	ctx := context.Background()
	apRepo := newMemoryAPRepo()
	procRepo := newStubProcRepo()
	procRepo.grns[1] = procurement.GoodsReceipt{
		CompanyID: testCompany, ID: 1,
		SupplierID: 10,
		POID:       22,
		Status:     procurement.GRNStatusPosted,
	}
	procRepo.grnLines[1] = []procurement.GRNLine{
		{ID: 1, ProductID: 100, Qty: 2, UnitCost: 50},
		{ID: 2, ProductID: 101, Qty: 1, UnitCost: 25},
	}
	procRepo.pos[22] = procurement.PurchaseOrder{
		CompanyID: testCompany, ID: 22,
		SupplierID: 10,
		Status:     procurement.POStatusApproved,
		Currency:   "USD",
	}
	procRepo.poLines[22] = []procurement.POLine{
		{ID: 220, POID: 22, ProductID: 100, Qty: 2, Price: 50},
		{ID: 221, POID: 22, ProductID: 101, Qty: 1, Price: 25},
	}
	apRepo.facts = map[int64]map[int64]OrderFact{22: {220: orderFact(220, 100, "50", "10", "2", "2", "0"), 221: orderFact(221, 101, "25", "0", "1", "1", "0")}}
	procSvc := procurement.NewService(nil, procRepo, nil, nil, nil, nil, nil)
	svc := NewService(apRepo, procSvc)

	dueDate := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	inv, err := svc.CreateAPInvoiceFromGRN(ctx, CreateAPInvoiceFromGRNInput{
		CompanyID: testCompany,
		GRNID:     1,
		DueDate:   dueDate,
		CreatedBy: 5,
		Number:    "INV-1",
	})
	require.NoError(t, err)
	require.Equal(t, int64(10), inv.SupplierID)
	require.NotNil(t, inv.GRNID)
	require.NotNil(t, inv.POID)
	require.Equal(t, int64(1), *inv.GRNID)
	require.Equal(t, int64(22), *inv.POID)
	require.Equal(t, "USD", inv.Currency)
	require.InDelta(t, 135.0, inv.Total, 0.001, "with the tax of the order")
	require.Len(t, apRepo.lines[inv.ID], 2)
}

// TestCreateAPInvoiceFromGRNLinksPOLines: grn_lines carry no po_line_id, so
// each invoice line is linked to a PO line of the GRN for the same product,
// from the lowest id on, as far as it goes; a GRN without a PO, or a product missing from the PO, is
// refused before anything is written.
func TestCreateAPInvoiceFromGRNLinksPOLines(t *testing.T) {
	tests := []struct {
		name        string
		grnPOID     int64
		grnLines    []procurement.GRNLine
		poLines     []procurement.POLine
		wantErr     error
		wantLinkIDs []int64
	}{
		{
			name:        "one line per product",
			grnPOID:     22,
			grnLines:    []procurement.GRNLine{{ID: 1, ProductID: 100, Qty: 2, UnitCost: 50}, {ID: 2, ProductID: 101, Qty: 1, UnitCost: 25}},
			poLines:     []procurement.POLine{{ID: 221, ProductID: 101, Qty: 1, Price: 25}, {ID: 220, ProductID: 100, Qty: 2, Price: 50}},
			wantLinkIDs: []int64{220, 221},
		},
		{
			name:        "repeated product fills its lines from the lowest id",
			grnPOID:     22,
			grnLines:    []procurement.GRNLine{{ID: 1, ProductID: 100, Qty: 2, UnitCost: 50}},
			poLines:     []procurement.POLine{{ID: 230, ProductID: 100, Qty: 1, Price: 50}, {ID: 225, ProductID: 100, Qty: 1, Price: 50}},
			wantLinkIDs: []int64{225, 230},
		},
		{
			name:     "product missing from the PO",
			grnPOID:  22,
			grnLines: []procurement.GRNLine{{ID: 1, ProductID: 100, Qty: 2, UnitCost: 50}, {ID: 2, ProductID: 999, Qty: 1, UnitCost: 25}},
			poLines:  []procurement.POLine{{ID: 220, ProductID: 100, Qty: 2, Price: 50}},
			wantErr:  ErrGRNLineHasNoPOLine,
		},
		{
			name:     "GRN without a PO",
			grnPOID:  0,
			grnLines: []procurement.GRNLine{{ID: 1, ProductID: 100, Qty: 2, UnitCost: 50}},
			wantErr:  ErrGRNHasNoPO,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			apRepo := newMemoryAPRepo()
			procRepo := newStubProcRepo()
			procRepo.grns[1] = procurement.GoodsReceipt{CompanyID: testCompany, ID: 1, SupplierID: 10, POID: tc.grnPOID, Status: procurement.GRNStatusPosted}
			procRepo.grnLines[1] = tc.grnLines
			procRepo.pos[22] = procurement.PurchaseOrder{CompanyID: testCompany, ID: 22, SupplierID: 10, Status: procurement.POStatusApproved}
			procRepo.poLines[22] = tc.poLines
			facts := map[int64]OrderFact{}
			for _, line := range tc.poLines {
				facts[line.ID] = orderFact(line.ID, line.ProductID, fmt.Sprint(line.Price), "0", fmt.Sprint(line.Qty), fmt.Sprint(line.Qty), "0")
			}
			apRepo.facts = map[int64]map[int64]OrderFact{22: facts}
			svc := NewService(apRepo, procurement.NewService(nil, procRepo, nil, nil, nil, nil, nil))

			inv, err := svc.CreateAPInvoiceFromGRN(context.Background(), CreateAPInvoiceFromGRNInput{CompanyID: testCompany, GRNID: 1, CreatedBy: 5, Number: "INV-GRN-1"})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, apRepo.invoices, "no invoice may be written")
				require.Empty(t, apRepo.lines, "no invoice line may be written")
				return
			}
			require.NoError(t, err)
			var got []int64
			for _, line := range apRepo.lines[inv.ID] {
				require.NotNil(t, line.POLineID, "line %d has no PO line", line.ID)
				got = append(got, *line.POLineID)
			}
			require.Equal(t, tc.wantLinkIDs, got)
		})
	}
}

func TestCreateAPInvoiceFromPO(t *testing.T) {
	ctx := context.Background()
	apRepo := newMemoryAPRepo()
	procRepo := newStubProcRepo()
	procRepo.pos[10] = procurement.PurchaseOrder{
		CompanyID: testCompany, ID: 10,
		SupplierID: 7,
		Status:     procurement.POStatusApproved,
		Currency:   "IDR",
	}
	procRepo.poLines[10] = []procurement.POLine{
		{ID: 1, ProductID: 500, Qty: 3, Price: 40, Note: "Test line"},
	}
	apRepo.facts = map[int64]map[int64]OrderFact{10: {1: orderFact(1, 500, "40", "0", "3", "0", "0")}}
	procSvc := procurement.NewService(nil, procRepo, nil, nil, nil, nil, nil)
	svc := NewService(apRepo, procSvc)

	inv, err := svc.CreateAPInvoiceFromPO(ctx, CreateAPInvoiceFromPOInput{
		CompanyID: testCompany,
		POID:      10,
		DueDate:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		CreatedBy: 1,
		Number:    "INV-PO-1",
	})
	require.NoError(t, err)
	require.Equal(t, int64(7), inv.SupplierID)
	require.Nil(t, inv.GRNID)
	require.NotNil(t, inv.POID)
	require.Equal(t, int64(10), *inv.POID)
	require.Equal(t, "IDR", inv.Currency)
	require.InDelta(t, 120.0, inv.Total, 0.001)

	apRepo.facts[10][1] = orderFact(1, 500, "40", "0", "3", "3", "3")
	_, err = svc.CreateAPInvoiceFromPO(ctx, CreateAPInvoiceFromPOInput{CompanyID: testCompany, POID: 10, CreatedBy: 1, Number: "INV-PO-2"})
	require.ErrorIs(t, err, ErrNothingToInvoice)
}

func TestRegisterAPPaymentMultiAllocation(t *testing.T) {
	ctx := context.Background()
	apRepo := newMemoryAPRepo()
	procRepo := newStubProcRepo()
	procSvc := procurement.NewService(nil, procRepo, nil, nil, nil, nil, nil)
	svc := NewService(apRepo, procSvc)

	apRepo.invoices[1] = APInvoice{ID: 1, CompanyID: &testCompany, SupplierID: 10, Total: 100, Status: APStatusPosted}
	apRepo.invoices[2] = APInvoice{ID: 2, CompanyID: &testCompany, SupplierID: 10, Total: 200, Status: APStatusPosted}

	_, err := svc.RegisterAPPayment(ctx, CreateAPPaymentInput{
		CompanyID: testCompany,
		Amount:    150,
		PaidAt:    time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		Method:    "TRANSFER",
		CreatedBy: 1,
		Allocations: []PaymentAllocationInput{
			{APInvoiceID: 1, Amount: 100},
			{APInvoiceID: 2, Amount: 50},
		},
	})
	require.NoError(t, err)
	require.Equal(t, APStatusPaid, apRepo.invoices[1].Status)
	require.Equal(t, APStatusPosted, apRepo.invoices[2].Status)
	require.NotEmpty(t, apRepo.payments)

	apRepo.invoices[3] = APInvoice{ID: 3, CompanyID: &testCompany, SupplierID: 99, Total: 50, Status: APStatusPosted}
	_, err = svc.RegisterAPPayment(ctx, CreateAPPaymentInput{
		CompanyID: testCompany,
		Amount:    150,
		PaidAt:    time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Method:    "TRANSFER",
		CreatedBy: 1,
		Allocations: []PaymentAllocationInput{
			{APInvoiceID: 1, Amount: 100},
			{APInvoiceID: 3, Amount: 50},
		},
	})
	require.Error(t, err)
}

func TestPostAPDebitNoteRejectsAmountAboveInvoiceBalance(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryAPRepo()
	repo.invoices[1] = APInvoice{ID: 1, CompanyID: &testCompany, SupplierID: 10, Total: 100, Status: APStatusPosted}
	repo.debitNotes[1] = &APDebitNote{ID: 1, APInvoiceID: 1, SupplierID: 10, Total: 120, Status: APDebitNoteStatusDraft}
	svc := NewService(repo, nil)

	err := svc.PostAPDebitNote(ctx, PostAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, PostedBy: 7})

	require.ErrorIs(t, err, ErrDebitExceedsBalance)
	require.Equal(t, APDebitNoteStatusDraft, repo.debitNotes[1].Status)
}

func TestPostAPDebitNoteAlreadyPostedIsIdempotent(t *testing.T) {
	repo := newMemoryAPRepo()
	repo.invoices[1] = APInvoice{ID: 1, CompanyID: &testCompany, SupplierID: 10, Total: 100, Status: APStatusPosted}
	repo.debitNotes[1] = &APDebitNote{ID: 1, APInvoiceID: 1, Status: APDebitNoteStatusPosted}
	taxFake := &taxPortFake{}
	svc := NewService(repo, nil)
	svc.SetTaxService(taxFake)

	err := svc.PostAPDebitNote(context.Background(), PostAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, PostedBy: 7})

	require.NoError(t, err)
	require.Zero(t, taxFake.debitNoteCalls, "already-posted endpoint must not duplicate the tax ISSUED hook")
}

func TestVoidAPDebitNoteRequiresReasonAndDraftStatus(t *testing.T) {
	repo := newMemoryAPRepo()
	repo.invoices[1] = APInvoice{ID: 1, CompanyID: &testCompany, SupplierID: 10, Total: 100, Status: APStatusPosted}
	repo.debitNotes[1] = &APDebitNote{ID: 1, APInvoiceID: 1, Status: APDebitNoteStatusDraft}
	svc := NewService(repo, nil)

	err := svc.VoidAPDebitNote(context.Background(), VoidAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, VoidedBy: 7})
	require.ErrorContains(t, err, "void reason required")

	err = svc.VoidAPDebitNote(context.Background(), VoidAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, VoidedBy: 7, VoidReason: "duplicate return"})
	require.NoError(t, err)
	require.Equal(t, APDebitNoteStatusVoid, repo.debitNotes[1].Status)

	err = svc.VoidAPDebitNote(context.Background(), VoidAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, VoidedBy: 7, VoidReason: "duplicate return"})
	require.ErrorIs(t, err, ErrInvalidStatus)
}

func TestPostAPDebitNoteRecordsTaxOnce(t *testing.T) {
	repo := newMemoryAPRepo()
	repo.invoices[1] = APInvoice{ID: 1, CompanyID: &testCompany, SupplierID: 10, Total: 100, Status: APStatusPosted}
	repo.debitNotes[1] = &APDebitNote{ID: 1, APInvoiceID: 1, SupplierID: 10, Total: 50, Status: APDebitNoteStatusDraft}
	taxFake := &taxPortFake{}
	svc := NewService(repo, nil)
	svc.SetTaxService(taxFake)

	require.NoError(t, svc.PostAPDebitNote(context.Background(), PostAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, PostedBy: 7}))
	require.NoError(t, svc.PostAPDebitNote(context.Background(), PostAPDebitNoteInput{CompanyID: testCompany, DebitNoteID: 1, PostedBy: 7}))
	require.Equal(t, 1, taxFake.debitNoteCalls)
	require.Equal(t, APDebitNoteStatusPosted, repo.debitNotes[1].Status)
}

func fmtInt(val int64) string {
	return strconv.FormatInt(val, 10)
}
