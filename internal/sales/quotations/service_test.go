package quotations

import (
	"context"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/stretchr/testify/require"
)

// memoryRepo stores quotations with their company. Like the pre-S2 SQL its
// reads and writes do not filter by company; every call records the company
// it received in companies. InsertLine models the SQL product guard:
// productCompany maps a product to its owner (nil = shared, absent = shared).
type memoryRepo struct {
	quotations     map[int64]*Quotation
	nextID         int64
	companies      []int64
	writes         int
	lines          []QuotationLine
	productCompany map[int64]*int64
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		quotations:     make(map[int64]*Quotation),
		nextID:         1,
		productCompany: make(map[int64]*int64),
	}
}

func (m *memoryRepo) WithTx(ctx context.Context, fn func(context.Context, Repository) error) error {
	return fn(ctx, m)
}

func (m *memoryRepo) Get(ctx context.Context, companyID, id int64) (*Quotation, error) {
	m.companies = append(m.companies, companyID)
	if q, ok := m.quotations[id]; ok {
		return q, nil
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*Quotation, error) {
	m.companies = append(m.companies, companyID)
	for _, q := range m.quotations {
		if q.DocNumber == docNumber {
			return q, nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) GetByCRMOpportunity(_ context.Context, companyID, opportunityID int64) (*Quotation, error) {
	m.companies = append(m.companies, companyID)
	for _, q := range m.quotations {
		if q.CRMOpportunityID != nil && *q.CRMOpportunityID == opportunityID {
			return q, nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) List(ctx context.Context, req ListQuotationsRequest) ([]QuotationWithDetails, int, error) {
	return nil, 0, nil
}

func (m *memoryRepo) Create(ctx context.Context, quotation Quotation) (int64, error) {
	id := m.nextID
	m.nextID++
	quotation.ID = id
	m.quotations[id] = &quotation
	return id, nil
}

func (m *memoryRepo) Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error {
	m.companies = append(m.companies, companyID)
	m.writes++
	if _, ok := m.quotations[id]; !ok {
		return ErrNotFound
	}
	return nil
}

func (m *memoryRepo) InsertLine(ctx context.Context, line QuotationLine) (int64, error) {
	q, ok := m.quotations[line.QuotationID]
	if !ok {
		return 0, ErrNotFound
	}
	if owner := m.productCompany[line.ProductID]; owner != nil && *owner != q.CompanyID {
		return 0, ErrProductNotAvailable
	}
	m.lines = append(m.lines, line)
	return int64(len(m.lines)), nil
}

func (m *memoryRepo) UpdateStatus(ctx context.Context, companyID, id int64, status QuotationStatus, userID int64, reason *string) error {
	m.companies = append(m.companies, companyID)
	m.writes++
	if q, ok := m.quotations[id]; ok {
		q.Status = status
		return nil
	}
	return ErrNotFound
}

func (m *memoryRepo) DeleteLines(ctx context.Context, quotationID int64) error {
	return nil
}

func (m *memoryRepo) GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error) {
	return "QT-001", nil
}

// mockCustomerRepo serves any customer id. owner maps a customer to its
// company; an unmapped customer belongs to the company asked for. Like the
// pre-S2 SQL it does not filter by company.
type mockCustomerRepo struct {
	customers.Repository
	owner map[int64]int64
}

func (m *mockCustomerRepo) Get(ctx context.Context, companyID, id int64) (*customers.Customer, error) {
	company := companyID
	if owner, ok := m.owner[id]; ok {
		company = owner
	}
	return &customers.Customer{ID: id, CompanyID: company, Name: "Test Customer"}, nil
}

func TestCreateQuotation(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{}
	svc := NewService(repo, custRepo)

	req := CreateQuotationRequest{
		CompanyID:  1,
		CustomerID: 1,
		QuoteDate:  time.Now(),
		ValidUntil: time.Now().AddDate(0, 1, 0),
		Lines: []CreateQuotationLineReq{
			{ProductID: 1, Quantity: 10, UnitPrice: 100, UOM: "PCS"},
		},
	}

	qt, err := svc.Create(context.Background(), req, 1)
	require.NoError(t, err)
	require.NotNil(t, qt)
	require.Equal(t, "QT-001", qt.DocNumber)
	require.Equal(t, QuotationStatusDraft, qt.Status)
}

func TestCreateQuotationByCRMOpportunityIsIdempotent(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{})
	opportunityID := int64(42)
	req := CreateQuotationRequest{
		CompanyID: 1, CustomerID: 1, CRMOpportunityID: &opportunityID,
		QuoteDate: time.Now(), ValidUntil: time.Now().AddDate(0, 1, 0),
		Lines: []CreateQuotationLineReq{{ProductID: 1, Quantity: 1, UnitPrice: 100, UOM: "PCS"}},
	}
	first, err := svc.Create(context.Background(), req, 1)
	require.NoError(t, err)
	second, err := svc.Create(context.Background(), req, 1)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Len(t, repo.quotations, 1)
}

func TestSubmitQuotation(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{}
	svc := NewService(repo, custRepo)

	repo.quotations[1] = &Quotation{
		ID:        1,
		CompanyID: 1,
		DocNumber: "QT-001",
		Status:    QuotationStatusDraft,
	}

	qt, err := svc.Submit(context.Background(), 1, 1, 1)
	require.NoError(t, err)

	updated, _ := repo.Get(context.Background(), 1, 1)
	require.Equal(t, QuotationStatusSubmitted, updated.Status)
	require.Equal(t, qt.Status, updated.Status)
}
