package ar

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type memoryARRepo struct {
	invoices       map[int64]*ARInvoice
	invoiceLines   map[int64][]ARInvoiceLine
	payments       map[int64]*ARPayment
	allocations    map[int64][]PaymentAllocationInput
	nextInvoiceID  int64
	nextPaymentID  int64
	nextLineID     int64
	invoiceCounter int64
	paymentCounter int64

	// customerCompany maps customer id to customers.company_id; customers
	// not listed belong to testCompanyID.
	customerCompany map[int64]int64
	// failWith, when set, is returned by every invoice read (a transient
	// database error).
	failWith error
	// listCompanies records the company filter of every list query
	// (ListARInvoices, ListARPayments, ListAROutstanding) so tests can assert
	// the session company reached the repository.
	listCompanies []int64
}

// testCompanyID is the company of every customer a test does not map.
const testCompanyID int64 = 1

func (r *memoryARRepo) companyOf(customerID int64) int64 {
	if c, ok := r.customerCompany[customerID]; ok {
		return c
	}
	return testCompanyID
}

func (r *memoryARRepo) InvoiceCompanyID(_ context.Context, invoiceID int64) (int64, error) {
	if r.failWith != nil {
		return 0, r.failWith
	}
	inv, ok := r.invoices[invoiceID]
	if !ok {
		return 0, ErrInvoiceNotFound
	}
	return r.companyOf(inv.CustomerID), nil
}

func (r *memoryARRepo) CustomerCompanyID(_ context.Context, customerID int64) (int64, error) {
	return r.companyOf(customerID), nil
}

func newMemoryARRepo() *memoryARRepo {
	return &memoryARRepo{
		invoices:     make(map[int64]*ARInvoice),
		invoiceLines: make(map[int64][]ARInvoiceLine),
		payments:     make(map[int64]*ARPayment),
		allocations:  make(map[int64][]PaymentAllocationInput),
	}
}

func (r *memoryARRepo) CreateARInvoice(ctx context.Context, input CreateARInvoiceInput) (*ARInvoice, error) {
	r.nextInvoiceID++
	inv := &ARInvoice{
		ID:              r.nextInvoiceID,
		Number:          input.Number,
		CustomerID:      input.CustomerID,
		SOID:            input.SOID,
		DeliveryOrderID: input.DeliveryOrderID,
		Currency:        input.Currency,
		Subtotal:        input.Subtotal,
		TaxAmount:       input.TaxAmount,
		Total:           input.Total,
		Status:          ARStatusDraft,
		DueAt:           input.DueDate,
		CreatedBy:       input.CreatedBy,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	r.invoices[inv.ID] = inv
	return inv, nil
}

func (r *memoryARRepo) CreateARInvoiceLine(ctx context.Context, invoiceID int64, line CreateARInvoiceLineInput) (*ARInvoiceLine, error) {
	r.nextLineID++
	l := ARInvoiceLine{
		ID:          r.nextLineID,
		ARInvoiceID: invoiceID,
		ProductID:   line.ProductID,
		Description: line.Description,
		Quantity:    line.Quantity,
		UnitPrice:   line.UnitPrice,
		DiscountPct: line.DiscountPct,
		TaxPct:      line.TaxPct,
	}
	r.invoiceLines[invoiceID] = append(r.invoiceLines[invoiceID], l)
	return &l, nil
}

func (r *memoryARRepo) GetARInvoice(ctx context.Context, id int64) (*ARInvoice, error) {
	inv, ok := r.invoices[id]
	if !ok {
		return nil, nil
	}
	return inv, nil
}

func (r *memoryARRepo) GetARInvoiceByDelivery(_ context.Context, deliveryOrderID int64) (*ARInvoice, error) {
	for _, invoice := range r.invoices {
		if invoice.DeliveryOrderID == deliveryOrderID && (invoice.Status == ARStatusPosted || invoice.Status == ARStatusPaid) {
			return invoice, nil
		}
	}
	return nil, ErrInvoiceNotFound
}

func (r *memoryARRepo) GetARInvoiceWithDetails(ctx context.Context, id int64) (*ARInvoiceWithDetails, error) {
	if r.failWith != nil {
		return nil, r.failWith
	}
	inv, ok := r.invoices[id]
	if !ok {
		return nil, nil
	}
	lines := r.invoiceLines[id]
	var paid float64
	for _, allocs := range r.allocations {
		for _, a := range allocs {
			if a.ARInvoiceID == id {
				paid += a.Amount
			}
		}
	}
	return &ARInvoiceWithDetails{
		ARInvoice:  *inv,
		Lines:      lines,
		PaidAmount: paid,
		Balance:    inv.Total - paid,
	}, nil
}

func (r *memoryARRepo) ListARInvoices(ctx context.Context, req ListARInvoicesRequest) ([]ARInvoice, error) {
	r.listCompanies = append(r.listCompanies, req.CompanyID)
	var out []ARInvoice
	for _, inv := range r.invoices {
		if req.Status != "" && inv.Status != req.Status {
			continue
		}
		if req.CustomerID != 0 && inv.CustomerID != req.CustomerID {
			continue
		}
		if r.companyOf(inv.CustomerID) != req.CompanyID {
			continue
		}
		out = append(out, *inv)
	}
	return out, nil
}

func (r *memoryARRepo) ListARInvoiceLines(ctx context.Context, invoiceID int64) ([]ARInvoiceLine, error) {
	return r.invoiceLines[invoiceID], nil
}

func (r *memoryARRepo) PostARInvoice(ctx context.Context, id int64, postedBy int64) error {
	inv, ok := r.invoices[id]
	if !ok {
		return ErrInvoiceNotFound
	}
	now := time.Now()
	inv.Status = ARStatusPosted
	inv.PostedAt = &now
	inv.PostedBy = &postedBy
	return nil
}

func (r *memoryARRepo) VoidARInvoice(ctx context.Context, id int64, voidedBy int64, reason string) error {
	inv, ok := r.invoices[id]
	if !ok {
		return ErrInvoiceNotFound
	}
	now := time.Now()
	inv.Status = ARStatusVoid
	inv.VoidedAt = &now
	inv.VoidedBy = &voidedBy
	inv.VoidReason = reason
	return nil
}

func (r *memoryARRepo) GetInvoiceBalance(ctx context.Context, id int64) (total, paid, balance float64, err error) {
	inv, ok := r.invoices[id]
	if !ok {
		return 0, 0, 0, ErrInvoiceNotFound
	}
	for _, allocs := range r.allocations {
		for _, a := range allocs {
			if a.ARInvoiceID == id {
				paid += a.Amount
			}
		}
	}
	return inv.Total, paid, inv.Total - paid, nil
}

func (r *memoryARRepo) CountInvoicesByDelivery(ctx context.Context, deliveryOrderID int64) (int, error) {
	count := 0
	for _, inv := range r.invoices {
		if inv.DeliveryOrderID == deliveryOrderID {
			count++
		}
	}
	return count, nil
}

func (r *memoryARRepo) GenerateInvoiceNumber(ctx context.Context) (string, error) {
	r.invoiceCounter++
	return "INV-TEST-" + string(rune('0'+r.invoiceCounter)), nil
}

func (r *memoryARRepo) CreateARPayment(ctx context.Context, input CreateARPaymentInput) (*ARPayment, error) {
	r.nextPaymentID++
	pay := &ARPayment{
		ID:        r.nextPaymentID,
		Number:    input.Number,
		Amount:    input.Amount,
		PaidAt:    input.PaidAt,
		Method:    input.Method,
		Note:      input.Note,
		CreatedBy: input.CreatedBy,
		CreatedAt: time.Now(),
	}
	r.payments[pay.ID] = pay
	return pay, nil
}

func (r *memoryARRepo) CreatePaymentAllocation(ctx context.Context, paymentID, invoiceID int64, amount float64) error {
	r.allocations[paymentID] = append(r.allocations[paymentID], PaymentAllocationInput{
		ARInvoiceID: invoiceID,
		Amount:      amount,
	})
	return nil
}

func (r *memoryARRepo) ListARPayments(ctx context.Context, companyID int64) ([]ARPayment, error) {
	r.listCompanies = append(r.listCompanies, companyID)
	var out []ARPayment
	for _, p := range r.payments {
		inv, ok := r.invoices[p.ARInvoiceID]
		if !ok || r.companyOf(inv.CustomerID) != companyID {
			continue
		}
		out = append(out, *p)
	}
	return out, nil
}

func (r *memoryARRepo) ListInvoicePayments(ctx context.Context, invoiceID int64) ([]ARPaymentSummary, error) {
	var out []ARPaymentSummary
	for payID, allocs := range r.allocations {
		for _, a := range allocs {
			if a.ARInvoiceID == invoiceID {
				pay := r.payments[payID]
				out = append(out, ARPaymentSummary{
					ID:              pay.ID,
					Number:          pay.Number,
					Amount:          pay.Amount,
					AllocatedAmount: a.Amount,
					PaidAt:          pay.PaidAt,
					Method:          pay.Method,
				})
			}
		}
	}
	return out, nil
}

func (r *memoryARRepo) GeneratePaymentNumber(ctx context.Context) (string, error) {
	r.paymentCounter++
	return "PAY-TEST-" + string(rune('0'+r.paymentCounter)), nil
}

func (r *memoryARRepo) EnqueueConnectorCommand(ctx context.Context, companyID int64, connectionID int64, commandType string, correlationID string, payload []byte) error {
	return nil
}

func (r *memoryARRepo) ListAROutstanding(ctx context.Context, companyID int64) ([]ARInvoice, error) {
	r.listCompanies = append(r.listCompanies, companyID)
	var out []ARInvoice
	for _, inv := range r.invoices {
		if inv.Status == ARStatusPosted && r.companyOf(inv.CustomerID) == companyID {
			out = append(out, *inv)
		}
	}
	return out, nil
}

func TestCreateARInvoice(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	dueDate := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	input := CreateARInvoiceInput{
		CustomerID: 100,
		SOID:       200,
		Number:     "INV-001",
		Currency:   "IDR",
		Subtotal:   1000,
		TaxAmount:  100,
		Total:      1100,
		DueDate:    dueDate,
		CreatedBy:  1,
		Lines: []CreateARInvoiceLineInput{
			{ProductID: 10, Description: "Product A", Quantity: 2, UnitPrice: 500},
		},
	}

	inv, err := svc.CreateARInvoice(ctx, testCompanyID, input)
	require.NoError(t, err)
	require.NotNil(t, inv)
	require.Equal(t, "INV-001", inv.Number)
	require.Equal(t, int64(100), inv.CustomerID)
	require.Equal(t, ARStatusDraft, inv.Status)
	require.Equal(t, 1100.0, inv.Total)

	lines := repo.invoiceLines[inv.ID]
	require.Len(t, lines, 1)
	require.Equal(t, "Product A", lines[0].Description)
}

func TestCreateARInvoiceTotals(t *testing.T) {
	tests := []struct {
		name                       string
		subtotal, taxAmount, total float64
		number                     string
		wantErr                    error
		wantSubtotal, wantTax      float64
		wantNumber                 string
	}{
		{name: "total only defaults subtotal to total", total: 1500, number: "CERT-AR-1", wantSubtotal: 1500, wantNumber: "CERT-AR-1"},
		{name: "explicit balanced split", subtotal: 1000, taxAmount: 110, total: 1110, number: "CERT-AR-2", wantSubtotal: 1000, wantTax: 110, wantNumber: "CERT-AR-2"},
		{name: "rounding within tolerance", subtotal: 1000.004, taxAmount: 0, total: 1000, number: "CERT-AR-3", wantSubtotal: 1000.004, wantNumber: "CERT-AR-3"},
		{name: "subtotal without tax below total", subtotal: 900, total: 1000, number: "CERT-AR-4", wantErr: ErrInvoiceTotalsMismatch},
		{name: "tax only does not default subtotal", taxAmount: 100, total: 1100, number: "CERT-AR-5", wantErr: ErrInvoiceTotalsMismatch},
		{name: "blank number is generated", total: 10, number: "   ", wantSubtotal: 10, wantNumber: "INV-TEST-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemoryARRepo()
			svc := NewService(repo)
			inv, err := svc.CreateARInvoice(context.Background(), testCompanyID, CreateARInvoiceInput{
				CustomerID: 1, Number: tc.number, Currency: "IDR",
				Subtotal: tc.subtotal, TaxAmount: tc.taxAmount, Total: tc.total,
			})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, repo.invoices, "no invoice may be written")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantNumber, inv.Number)
			require.Equal(t, tc.wantSubtotal, inv.Subtotal)
			require.Equal(t, tc.wantTax, inv.TaxAmount)
		})
	}
}

func TestCreateARInvoiceRequiresCustomerID(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	_, err := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		Total: 100,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "customer ID required")
}

func TestCreateARInvoiceRequiresPositiveTotal(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	_, err := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Total:      0,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "total must be positive")
}

func TestPostARInvoice(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	inv, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Number:     "INV-002",
		Total:      500,
		CreatedBy:  1,
	})

	err := svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{
		InvoiceID: inv.ID,
		PostedBy:  2,
	})
	require.NoError(t, err)

	updated, _ := repo.GetARInvoice(ctx, inv.ID)
	require.Equal(t, ARStatusPosted, updated.Status)
	require.NotNil(t, updated.PostedAt)
}

func TestPostARInvoiceInvalidStatus(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	inv, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Number:     "INV-003",
		Total:      500,
		CreatedBy:  1,
	})

	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 1})

	err := svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 1})
	require.Error(t, err)
	require.Equal(t, ErrInvalidStatus, err)
}

func TestVoidARInvoice(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	inv, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Number:     "INV-004",
		Total:      500,
		CreatedBy:  1,
	})

	err := svc.VoidARInvoice(ctx, testCompanyID, VoidARInvoiceInput{
		InvoiceID:  inv.ID,
		VoidedBy:   3,
		VoidReason: "Customer cancelled",
	})
	require.NoError(t, err)

	updated, _ := repo.GetARInvoice(ctx, inv.ID)
	require.Equal(t, ARStatusVoid, updated.Status)
	require.Equal(t, "Customer cancelled", updated.VoidReason)
}

func TestRegisterARPayment(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	inv, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Number:     "INV-005",
		Total:      1000,
		CreatedBy:  1,
	})
	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 1})

	paidAt := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	pay, err := svc.RegisterARPayment(ctx, testCompanyID, CreateARPaymentInput{
		Number:    "PAY-001",
		Amount:    500,
		PaidAt:    paidAt,
		Method:    "transfer",
		Note:      "Partial payment",
		CreatedBy: 2,
		Allocations: []PaymentAllocationInput{
			{ARInvoiceID: inv.ID, Amount: 500},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, pay)
	require.Equal(t, "PAY-001", pay.Number)
	require.Equal(t, 500.0, pay.Amount)

	_, paid, balance, _ := repo.GetInvoiceBalance(ctx, inv.ID)
	require.Equal(t, 500.0, paid)
	require.Equal(t, 500.0, balance)
}

func TestRegisterARPaymentExceedsBalance(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	inv, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{
		CustomerID: 100,
		Number:     "INV-006",
		Total:      100,
		CreatedBy:  1,
	})
	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 1})

	_, err := svc.RegisterARPayment(ctx, testCompanyID, CreateARPaymentInput{
		Number:    "PAY-002",
		Amount:    200,
		CreatedBy: 2,
		Allocations: []PaymentAllocationInput{
			{ARInvoiceID: inv.ID, Amount: 200},
		},
	})
	require.Error(t, err)
	require.Equal(t, ErrInsufficientAmount, err)
}

func TestListARInvoices(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	_, _ = svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-A", Total: 100, CreatedBy: 1})
	inv2, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-B", Total: 200, CreatedBy: 1})
	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv2.ID, PostedBy: 1})

	all, err := svc.ListARInvoices(ctx, testCompanyID, ListARInvoicesRequest{})
	require.NoError(t, err)
	require.Len(t, all, 2)

	posted, err := svc.ListARInvoices(ctx, testCompanyID, ListARInvoicesRequest{Status: ARStatusPosted})
	require.NoError(t, err)
	require.Len(t, posted, 1)
	require.Equal(t, "INV-B", posted[0].Number)
}

func TestCalculateARAging(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)

	now := time.Now()
	current := now.AddDate(0, 0, 5)
	overdue30 := now.AddDate(0, 0, -20)
	overdue60 := now.AddDate(0, 0, -50)

	inv1, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-C1", Total: 100, DueDate: current, CreatedBy: 1})
	inv2, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-C2", Total: 200, DueDate: overdue30, CreatedBy: 1})
	inv3, _ := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-C3", Total: 300, DueDate: overdue60, CreatedBy: 1})

	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv1.ID, PostedBy: 1})
	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv2.ID, PostedBy: 1})
	_ = svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv3.ID, PostedBy: 1})

	bucket, err := svc.CalculateARAging(ctx, testCompanyID, now)
	require.NoError(t, err)
	require.Equal(t, 100.0, bucket.Current)
	require.Equal(t, 200.0, bucket.Bucket30)
	require.Equal(t, 300.0, bucket.Bucket60)
}

type arAccountingCapture struct{ postedBy []int64 }

func (a *arAccountingCapture) CreateARPostingJournal(_ context.Context, invoice *ARInvoice) error {
	var by int64
	if invoice.PostedBy != nil {
		by = *invoice.PostedBy
	}
	a.postedBy = append(a.postedBy, by)
	return nil
}

func (a *arAccountingCapture) CreateARCreditNoteJournal(context.Context, *ARCreditNote) error {
	return nil
}

// TestPostARInvoiceJournalCarriesPoster: the journal is posted as the posting
// user (audit_logs.actor_id cannot be 0).
func TestPostARInvoiceJournalCarriesPoster(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryARRepo()
	svc := NewService(repo)
	accounting := &arAccountingCapture{}
	svc.SetAccountingService(accounting)

	inv, err := svc.CreateARInvoice(ctx, testCompanyID, CreateARInvoiceInput{CustomerID: 100, Number: "INV-ACT", Total: 500, CreatedBy: 1})
	require.NoError(t, err)
	require.NoError(t, svc.PostARInvoice(ctx, testCompanyID, PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: 2}))
	require.Equal(t, []int64{2}, accounting.postedBy)
}
