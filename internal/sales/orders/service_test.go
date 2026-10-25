package orders

import (
	"context"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/stretchr/testify/require"
)

// memoryRepo stores orders with their company. Like the pre-S2 SQL its reads
// and writes do not filter by company; every call records the company it
// received in companies. InsertLine models the SQL product guard
// (productCompany: product -> owner, nil or absent = shared) and
// warehouseCompany answers WarehouseBelongsToCompany (absent = the company
// asked for).
type memoryRepo struct {
	orders           map[int64]*SalesOrder
	nextID           int64
	companies        []int64
	writes           int
	lines            []SalesOrderLine
	convertedQuotes  []int64
	productCompany   map[int64]*int64
	warehouseCompany map[int64]int64
	warehouseChecks  int
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		orders:           make(map[int64]*SalesOrder),
		nextID:           1,
		productCompany:   make(map[int64]*int64),
		warehouseCompany: make(map[int64]int64),
	}
}

func (m *memoryRepo) WithTx(ctx context.Context, fn func(context.Context, Repository) error) error {
	return fn(ctx, m)
}

func (m *memoryRepo) Get(ctx context.Context, companyID, id int64) (*SalesOrder, error) {
	m.companies = append(m.companies, companyID)
	if order, ok := m.orders[id]; ok {
		return order, nil
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*SalesOrder, error) {
	m.companies = append(m.companies, companyID)
	for _, o := range m.orders {
		if o.DocNumber == docNumber {
			return o, nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryRepo) List(ctx context.Context, req ListSalesOrdersRequest) ([]SalesOrderWithDetails, int, error) {
	return nil, 0, nil
}

func (m *memoryRepo) Create(ctx context.Context, order SalesOrder) (int64, error) {
	id := m.nextID
	m.nextID++
	order.ID = id
	m.orders[id] = &order
	return id, nil
}

func (m *memoryRepo) Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error {
	m.companies = append(m.companies, companyID)
	m.writes++
	if _, ok := m.orders[id]; !ok {
		return ErrNotFound
	}
	return nil
}

func (m *memoryRepo) InsertLine(ctx context.Context, line SalesOrderLine) (int64, error) {
	o, ok := m.orders[line.SalesOrderID]
	if !ok {
		return 0, ErrNotFound
	}
	if owner := m.productCompany[line.ProductID]; owner != nil && *owner != o.CompanyID {
		return 0, ErrProductNotAvailable
	}
	m.lines = append(m.lines, line)
	return int64(len(m.lines)), nil
}

func (m *memoryRepo) UpdateStatus(ctx context.Context, companyID, id int64, status SalesOrderStatus, userID int64, reason *string) error {
	m.companies = append(m.companies, companyID)
	m.writes++
	if o, ok := m.orders[id]; ok {
		o.Status = status
		return nil
	}
	return ErrNotFound
}

func (m *memoryRepo) UpdateQuotationStatus(ctx context.Context, companyID, quotationID int64, status quotations.QuotationStatus) error {
	m.companies = append(m.companies, companyID)
	m.convertedQuotes = append(m.convertedQuotes, quotationID)
	return nil
}

func (m *memoryRepo) WarehouseBelongsToCompany(ctx context.Context, companyID, warehouseID int64) (bool, error) {
	m.warehouseChecks++
	owner, ok := m.warehouseCompany[warehouseID]
	return !ok || owner == companyID, nil
}

func (m *memoryRepo) DeleteLines(ctx context.Context, orderID int64) error {
	return nil
}

func (m *memoryRepo) GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error) {
	return "SO-001", nil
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

// mockQuoteRepo serves the quotations in items without filtering by
// company and records the company each Get received.
type mockQuoteRepo struct {
	quotations.Repository
	items     map[int64]*quotations.Quotation
	companies []int64
}

func (m *mockQuoteRepo) Get(ctx context.Context, companyID, id int64) (*quotations.Quotation, error) {
	m.companies = append(m.companies, companyID)
	if q, ok := m.items[id]; ok {
		return q, nil
	}
	return nil, quotations.ErrNotFound
}

func TestCreateSalesOrder(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{}
	quoteRepo := &mockQuoteRepo{}
	svc := NewService(repo, custRepo, quoteRepo)

	req := CreateSalesOrderRequest{
		CompanyID:  1,
		CustomerID: 1,
		OrderDate:  time.Now(),
		Lines: []CreateSalesOrderLineReq{
			{ProductID: 1, FulfillmentWarehouseID: 2, Quantity: 10, UnitPrice: 100, UOM: "PCS"},
		},
	}

	order, err := svc.Create(context.Background(), req, 1)
	require.NoError(t, err)
	require.NotNil(t, order)
	require.Equal(t, "SO-001", order.DocNumber)
	require.Equal(t, SalesOrderStatusDraft, order.Status)
}

func TestCreateSalesOrderRequiresLineFulfillmentWarehouse(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Create(context.Background(), CreateSalesOrderRequest{
		CompanyID: 1, CustomerID: 1, OrderDate: time.Now(),
		Lines: []CreateSalesOrderLineReq{{ProductID: 1, Quantity: 1, UnitPrice: 10, UOM: "PCS"}},
	}, 1)
	require.ErrorContains(t, err, "fulfillment warehouse")
}

func TestConfirmSalesOrder(t *testing.T) {
	repo := newMemoryRepo()
	custRepo := &mockCustomerRepo{}
	quoteRepo := &mockQuoteRepo{}
	svc := NewService(repo, custRepo, quoteRepo)

	repo.orders[1] = &SalesOrder{
		ID:        1,
		CompanyID: 1,
		DocNumber: "SO-001",
		Status:    SalesOrderStatusDraft,
		Lines: []SalesOrderLine{
			{ID: 1, ProductID: 1, Quantity: 10, UnitPrice: 100},
		},
	}

	order, err := svc.Confirm(context.Background(), 1, 1, 1)
	require.NoError(t, err)

	updated, _ := repo.Get(context.Background(), 1, 1)
	require.Equal(t, SalesOrderStatusConfirmed, updated.Status)
	require.Equal(t, order.Status, updated.Status)
}
