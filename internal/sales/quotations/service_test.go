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

	fromCalls   [][]QuotationStatus
	afterGet    func()
	deleteLines int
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
		c := *q
		if m.afterGet != nil {
			f := m.afterGet
			m.afterGet = nil
			defer f()
		}
		return &c, nil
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
	q, ok := m.quotations[id]
	if !ok {
		return ErrNotFound
	}
	if q.Status != QuotationStatusDraft {
		return ErrInvalidStatus
	}
	return nil
}

func (m *memoryRepo) InsertLine(ctx context.Context, _ int64, line QuotationLine) (int64, error) {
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

func (m *memoryRepo) UpdateStatus(ctx context.Context, companyID, id int64, from []QuotationStatus, status QuotationStatus, userID int64, reason *string) error {
	m.companies = append(m.companies, companyID)
	m.fromCalls = append(m.fromCalls, from)
	q, ok := m.quotations[id]
	if !ok {
		return ErrNotFound
	}
	for _, f := range from {
		if q.Status == f {
			m.writes++
			q.Status = status
			return nil
		}
	}
	return ErrInvalidStatus
}

func (m *memoryRepo) DeleteLines(ctx context.Context, quotationID int64) error {
	m.deleteLines++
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
	return &customers.Customer{ID: id, CompanyID: company, Name: "Test Customer", IsActive: true}, nil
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
		Currency:   "IDR",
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
		QuoteDate: time.Now(), ValidUntil: time.Now().AddDate(0, 1, 0), Currency: "IDR",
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
		Status:    QuotationStatusDraft, ValidUntil: time.Now().AddDate(0, 1, 0),
		Lines: []QuotationLine{{ProductID: 1, Quantity: 1, UOM: "PCS", UnitPrice: 10}},
	}

	qt, err := svc.Submit(context.Background(), 1, 1, 1)
	require.NoError(t, err)

	updated, _ := repo.Get(context.Background(), 1, 1)
	require.Equal(t, QuotationStatusSubmitted, updated.Status)
	require.Equal(t, qt.Status, updated.Status)
}

func seedQuotation(m *memoryRepo, status QuotationStatus) {
	m.quotations[1] = &Quotation{ID: 1, CompanyID: 1, DocNumber: "QT-001", Status: status, ValidUntil: time.Now().AddDate(0, 1, 0),
		Lines: []QuotationLine{{ProductID: 1, Quantity: 1, UOM: "PCS", UnitPrice: 10}}}
}

func TestQuotationTransitionsPassExpectedStatus(t *testing.T) {
	cases := []struct {
		name   string
		start  QuotationStatus
		run    func(*Service) error
		expect []QuotationStatus
	}{
		{"submit", QuotationStatusDraft, func(s *Service) error { _, err := s.Submit(context.Background(), 1, 1, 1); return err }, []QuotationStatus{QuotationStatusDraft}},
		{"approve", QuotationStatusSubmitted, func(s *Service) error { _, err := s.Approve(context.Background(), 1, 1, 1); return err }, []QuotationStatus{QuotationStatusSubmitted}},
		{"reject", QuotationStatusSubmitted, func(s *Service) error { _, err := s.Reject(context.Background(), 1, 1, 1, "no"); return err }, []QuotationStatus{QuotationStatusSubmitted}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemoryRepo()
			seedQuotation(repo, tc.start)
			svc := NewService(repo, &mockCustomerRepo{})
			require.NoError(t, tc.run(svc))
			require.Equal(t, [][]QuotationStatus{tc.expect}, repo.fromCalls)
		})
	}
}

func TestQuotationApproveLosingTheRaceIsInvalidStatus(t *testing.T) {
	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusSubmitted)
	repo.afterGet = func() { repo.quotations[1].Status = QuotationStatusRejected }
	svc := NewService(repo, &mockCustomerRepo{})

	_, err := svc.Approve(context.Background(), 1, 1, 1)
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.Equal(t, QuotationStatusRejected, repo.quotations[1].Status)
	require.Zero(t, repo.writes)
}

func TestQuotationUpdateHeaderIsConditionalAndAbortsBeforeLines(t *testing.T) {
	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusDraft)
	repo.afterGet = func() { repo.quotations[1].Status = QuotationStatusSubmitted }
	svc := NewService(repo, &mockCustomerRepo{})
	lines := []CreateQuotationLineReq{{ProductID: 1, Quantity: 1, UnitPrice: 1, UOM: "PCS"}}

	_, err := svc.Update(context.Background(), 1, 1, UpdateQuotationRequest{Lines: &lines})
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.Zero(t, repo.deleteLines)
	require.Empty(t, repo.lines)
}

func TestQuotationUpdateRunsHeaderUpdateEvenWithoutFieldChanges(t *testing.T) {
	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusDraft)
	svc := NewService(repo, &mockCustomerRepo{})

	_, err := svc.Update(context.Background(), 1, 1, UpdateQuotationRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, repo.writes)
}

// TestAnExpiredQuotationGoesNoFurther: it can still be rejected.
func TestAnExpiredQuotationGoesNoFurther(t *testing.T) {
	repo := newMemoryRepo()
	seedQuotation(repo, QuotationStatusDraft)
	svc := NewService(repo, &mockCustomerRepo{})
	repo.quotations[1].ValidUntil = time.Now().AddDate(0, 0, -2)
	_, err := svc.Submit(context.Background(), 1, 1, 1)
	require.ErrorIs(t, err, ErrExpired)
	repo.quotations[1].Status = QuotationStatusSubmitted
	_, err = svc.Approve(context.Background(), 1, 1, 1)
	require.ErrorIs(t, err, ErrExpired)
	_, err = svc.Reject(context.Background(), 1, 1, 1, "too late")
	require.NoError(t, err)
}
