package orders

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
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

	// calls logs the guard and status calls in order.
	calls []string
	// fromCalls records the expected statuses each UpdateStatus received.
	fromCalls [][]SalesOrderStatus
	// afterGet runs once after the first Get returned (a concurrent writer
	// that changes the order between the service's read and its write).
	afterGet func()
	// openDeliveries / delivered answer the Cancel guard queries.
	openDeliveries, pendingDeliveries int64
	delivered                         float64
	deleteLines                       int

	// inTx is true while WithTx runs fn; mappings records every
	// CreateOrderMapping call (with inTx at the time) and mappingErr is
	// returned from it.
	inTx       bool
	mappings   []recordedMapping
	mappingErr error

	// What the customer may owe and owes, and what was recorded about it.
	inactive              bool
	creditLimit, invoiced fx.Decimal
	ordered               map[string]fx.Decimal
	audited               []shared.AuditLog
}

type recordedMapping struct {
	companyID, orderID int64
	mapping            ExternalOrderMapping
	inTx               bool
}

func (m *memoryRepo) CreditTerms(context.Context, int64, int64, int64, time.Time) (CreditTerms, error) {
	return CreditTerms{Active: !m.inactive, Limit: m.creditLimit, Currency: "IDR", Invoiced: m.invoiced, Ordered: m.ordered}, nil
}

func (m *memoryRepo) CountPendingDeliveries(context.Context, int64, int64) (int64, error) {
	m.calls = append(m.calls, "pending")
	return m.pendingDeliveries, nil
}

func (m *memoryRepo) LockCredit(context.Context, int64, int64, int64) error {
	m.calls = append(m.calls, "lock:credit")
	return nil
}

func (m *memoryRepo) Audit(_ context.Context, log shared.AuditLog) error {
	m.audited = append(m.audited, log)
	return nil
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
	m.inTx = true
	defer func() { m.inTx = false }()
	return fn(ctx, m)
}

func (m *memoryRepo) CreateOrderMapping(ctx context.Context, companyID, orderID int64, mapping ExternalOrderMapping) error {
	m.mappings = append(m.mappings, recordedMapping{companyID: companyID, orderID: orderID, mapping: mapping, inTx: m.inTx})
	return m.mappingErr
}

func (m *memoryRepo) Get(ctx context.Context, companyID, id int64) (*SalesOrder, error) {
	m.companies = append(m.companies, companyID)
	if order, ok := m.orders[id]; ok {
		c := *order
		if m.afterGet != nil {
			f := m.afterGet
			m.afterGet = nil
			defer f()
		}
		return &c, nil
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
	m.calls = append(m.calls, "update")
	o, ok := m.orders[id]
	if !ok {
		return ErrNotFound
	}
	if o.Status != SalesOrderStatusDraft {
		return ErrInvalidStatus
	}
	return nil
}

func (m *memoryRepo) InsertLine(ctx context.Context, _ int64, line SalesOrderLine) (int64, error) {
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

func (m *memoryRepo) UpdateStatus(ctx context.Context, companyID, id int64, from []SalesOrderStatus, status SalesOrderStatus, userID int64, reason *string) error {
	m.companies = append(m.companies, companyID)
	m.fromCalls = append(m.fromCalls, from)
	m.calls = append(m.calls, "status")
	o, ok := m.orders[id]
	if !ok {
		return ErrNotFound
	}
	for _, f := range from {
		if o.Status == f {
			m.writes++
			o.Status = status
			return nil
		}
	}
	return ErrInvalidStatus
}

func (m *memoryRepo) WithTxIsolation(ctx context.Context, _ pgx.TxIsoLevel, fn func(context.Context, Repository) error) error {
	m.calls = append(m.calls, "tx:"+"isolated")
	return fn(ctx, m)
}

func (m *memoryRepo) LockLines(ctx context.Context, orderID int64) error {
	m.calls = append(m.calls, "lock")
	return nil
}

func (m *memoryRepo) CountOpenDeliveries(ctx context.Context, _, orderID int64) (int64, error) {
	m.calls = append(m.calls, "count")
	return m.openDeliveries, nil
}

func (m *memoryRepo) DeliveredQuantity(ctx context.Context, orderID int64) (float64, error) {
	m.calls = append(m.calls, "delivered")
	return m.delivered, nil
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
	m.deleteLines++
	m.calls = append(m.calls, "delete-lines")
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
	return &customers.Customer{ID: id, CompanyID: company, Name: "Test Customer", IsActive: true}, nil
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
		Currency:   "IDR",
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
		CompanyID: 1, CustomerID: 1, OrderDate: time.Now(), Currency: "IDR",
		Lines: []CreateSalesOrderLineReq{{ProductID: 1, Quantity: 1, UnitPrice: 10, UOM: "PCS"}},
	}, 1)
	require.ErrorContains(t, err, "fulfillment_warehouse_id is required")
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

func draftOrder(m *memoryRepo, status SalesOrderStatus) {
	m.orders[1] = &SalesOrder{ID: 1, CompanyID: 1, DocNumber: "SO-001", Status: status}
}

func TestConfirmPassesExpectedStatus(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusDraft)
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Confirm(context.Background(), 1, 1, 1)
	require.NoError(t, err)
	require.Equal(t, [][]SalesOrderStatus{{SalesOrderStatusDraft}}, repo.fromCalls)
}

func TestConfirmLosingTheRaceIsInvalidStatus(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusDraft)
	// A concurrent Confirm commits between this call's read and its write.
	repo.afterGet = func() { repo.orders[1].Status = SalesOrderStatusConfirmed }
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Confirm(context.Background(), 1, 1, 1)
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.Zero(t, repo.writes, "the stale transition must not write")
}

func TestCancelPassesExpectedStatuses(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusConfirmed)
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Cancel(context.Background(), 1, 1, 1, "customer withdrew")
	require.NoError(t, err)
	require.Equal(t, [][]SalesOrderStatus{{SalesOrderStatusDraft, SalesOrderStatusConfirmed, SalesOrderStatusProcessing}}, repo.fromCalls)
}

func TestCancelLocksLinesBeforeCountingDeliveries(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusConfirmed)
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Cancel(context.Background(), 1, 1, 1, "r")
	require.NoError(t, err)
	var guard []string
	for _, c := range repo.calls {
		if c != "tx:isolated" {
			guard = append(guard, c)
		}
	}
	require.Equal(t, []string{"lock", "pending", "count", "delivered", "status"}, guard)
	require.Contains(t, repo.calls, "tx:isolated", "the guard runs in the isolated transaction")
}

func TestCancelRefusedWithDeliveriesUnderWay(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusConfirmed)
	repo.openDeliveries, repo.pendingDeliveries = 1, 1
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Cancel(context.Background(), 1, 1, 1, "r")
	require.ErrorIs(t, err, ErrHasDeliveries)
	require.Equal(t, SalesOrderStatusConfirmed, repo.orders[1].Status)
}

// TestCancelTheRest: an order of which a part was delivered is done, and not cancelled.
func TestCancelTheRest(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusProcessing)
	repo.openDeliveries, repo.delivered = 1, 3
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	order, err := svc.Cancel(context.Background(), 1, 1, 1, "no more needed")
	require.NoError(t, err)
	require.Equal(t, SalesOrderStatusCompleted, order.Status)
}

func TestUpdateHeaderIsConditionalAndAbortsBeforeLines(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusDraft)
	// The order is confirmed after the service read it as DRAFT.
	repo.afterGet = func() { repo.orders[1].Status = SalesOrderStatusConfirmed }
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	lines := []CreateSalesOrderLineReq{{ProductID: 1, FulfillmentWarehouseID: 2, Quantity: 1, UnitPrice: 1, UOM: "PCS"}}

	_, err := svc.Update(context.Background(), 1, 1, UpdateSalesOrderRequest{Lines: &lines})
	require.ErrorIs(t, err, ErrInvalidStatus)
	require.Zero(t, repo.deleteLines, "lines must not be deleted when the header is no longer DRAFT")
	require.Empty(t, repo.lines)
}

func TestUpdateRunsHeaderUpdateEvenWithoutFieldChanges(t *testing.T) {
	repo := newMemoryRepo()
	draftOrder(repo, SalesOrderStatusDraft)
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})

	_, err := svc.Update(context.Background(), 1, 1, UpdateSalesOrderRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, repo.writes, "the conditional header UPDATE runs (and bumps updated_at) unconditionally")
}
