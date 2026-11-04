package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/stretchr/testify/require"
)

const (
	mpCompany    = int64(3)
	mpConnection = int64(70)
	mpSystemUser = int64(42)
)

// fakeMappings answers GetObjectMappingByRemote from rows keyed by
// "type/id"; errs overrides a key with an error. Missing keys are
// pgx.ErrNoRows, as the sqlc query reports them.
type fakeMappings struct {
	rows    map[string]int64
	errs    map[string]error
	queries []ObjectMappingQuery
}

func (f *fakeMappings) GetObjectMappingByRemote(_ context.Context, q ObjectMappingQuery) (connectors.ObjectMapping, error) {
	f.queries = append(f.queries, q)
	key := q.RemoteEntityType + "/" + q.RemoteEntityID
	if err, ok := f.errs[key]; ok {
		return connectors.ObjectMapping{}, err
	}
	id, ok := f.rows[key]
	if !ok {
		return connectors.ObjectMapping{}, pgx.ErrNoRows
	}
	return connectors.ObjectMapping{
		ID: 1, CompanyID: q.CompanyID, ConnectionID: q.ConnectionID,
		RemoteEntityType: q.RemoteEntityType, RemoteEntityID: q.RemoteEntityID, LocalEntityID: id,
	}, nil
}

// fakeUsers answers UserIsActive: active users are true, others false.
type fakeUsers struct {
	active  map[int64]bool
	err     error
	queried []int64
}

func (f *fakeUsers) UserIsActive(_ context.Context, id int64) (bool, error) {
	f.queried = append(f.queried, id)
	if f.err != nil {
		return false, f.err
	}
	return f.active[id], nil
}

type createCall struct {
	req       CreateSalesOrderRequest
	createdBy int64
	mapping   ExternalOrderMapping
}

// recordingService records every CreateWithMapping call and returns err.
type recordingService struct {
	calls []createCall
	err   error
}

func (r *recordingService) CreateWithMapping(_ context.Context, req CreateSalesOrderRequest, createdBy int64, m ExternalOrderMapping) (*SalesOrder, error) {
	r.calls = append(r.calls, createCall{req: req, createdBy: createdBy, mapping: m})
	if r.err != nil {
		return nil, r.err
	}
	return &SalesOrder{ID: 501, CompanyID: req.CompanyID}, nil
}

// standardMappings maps customer 77, the guest customer, variants 555 and
// 556 and the default warehouse.
func standardMappings() *fakeMappings {
	return &fakeMappings{rows: map[string]int64{
		"customer/77":       11,
		"customer/guest":    12,
		"product/555":       21,
		"product/556":       22,
		"warehouse/default": 31,
	}, errs: map[string]error{}}
}

func shopifyOrderPayload(t *testing.T, mutate func(*shopify.ShopifyOrder)) []byte {
	t.Helper()
	o := shopify.ShopifyOrder{
		ID: 9001, Name: "#1001", Currency: "IDR",
		Customer: shopify.ShopifyCustomer{ID: 77},
		LineItems: []shopify.ShopifyLineItem{
			{VariantID: 555, Title: "Widget", Quantity: 2, Price: "12.345"},
			{VariantID: 556, Title: "Gadget", Quantity: 1, Price: "100"},
		},
	}
	if mutate != nil {
		mutate(&o)
	}
	b, err := json.Marshal(o)
	require.NoError(t, err)
	return b
}

func createdEvent(payload []byte) *connectors.CanonicalEvent {
	return &connectors.CanonicalEvent{
		CompanyID: mpCompany, ConnectionID: mpConnection,
		EventType: MarketplaceOrderCreatedEvent, Payload: payload,
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func remoteConstraintViolation() error {
	return fmt.Errorf("create order mapping: %w", &pgconn.PgError{
		Code: "23505", ConstraintName: MarketplaceRemoteMappingConstraint,
	})
}

// TestMarketplaceOrderCreated covers dedupe, the no-fallback mapping rules,
// the system user check and payload validation of handleOrderCreated.
func TestMarketplaceOrderCreated(t *testing.T) {
	dbErr := errors.New("connection reset")
	tests := []struct {
		name       string
		mutate     func(*shopify.ShopifyOrder)
		mappings   func(*fakeMappings)
		users      *fakeUsers
		systemUser int64
		serviceErr error
		wantErr    error  // errors.Is target; nil = success
		wantPgErr  string // constraint of the *pgconn.PgError the error must carry
		wantCreate bool
	}{
		{name: "happy path", wantCreate: true},
		{
			name:     "already imported (order mapping exists)",
			mappings: func(m *fakeMappings) { m.rows["order/9001"] = 900 },
		},
		{
			name:     "order mapping lookup fails",
			mappings: func(m *fakeMappings) { m.errs["order/9001"] = dbErr },
			wantErr:  dbErr,
		},
		{
			name:     "customer mapping missing",
			mappings: func(m *fakeMappings) { delete(m.rows, "customer/77") },
			wantErr:  ErrMappingMissing,
		},
		{
			name:     "guest mapping missing",
			mutate:   func(o *shopify.ShopifyOrder) { o.Customer.ID = 0 },
			mappings: func(m *fakeMappings) { delete(m.rows, "customer/guest") },
			wantErr:  ErrMappingMissing,
		},
		{
			name:     "product mapping missing",
			mappings: func(m *fakeMappings) { delete(m.rows, "product/556") },
			wantErr:  ErrMappingMissing,
		},
		{
			name:     "warehouse mapping missing",
			mappings: func(m *fakeMappings) { delete(m.rows, "warehouse/default") },
			wantErr:  ErrMappingMissing,
		},
		{
			name:     "customer mapping lookup fails",
			mappings: func(m *fakeMappings) { m.errs["customer/77"] = dbErr },
			wantErr:  dbErr,
		},
		{
			name:     "product mapping lookup fails",
			mappings: func(m *fakeMappings) { m.errs["product/555"] = dbErr },
			wantErr:  dbErr,
		},
		{
			name:     "warehouse mapping lookup fails",
			mappings: func(m *fakeMappings) { m.errs["warehouse/default"] = dbErr },
			wantErr:  dbErr,
		},
		{name: "system user unset", systemUser: -1, wantErr: ErrConfiguration},
		{name: "system user inactive", users: &fakeUsers{active: map[int64]bool{mpSystemUser: false}}, wantErr: ErrConfiguration},
		{name: "system user missing", users: &fakeUsers{active: map[int64]bool{}}, wantErr: ErrConfiguration},
		{name: "system user lookup fails", users: &fakeUsers{err: dbErr}, wantErr: dbErr},
		{
			name:    "unparseable price",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[1].Price = "12,50" },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "infinite price",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[1].Price = "Infinity" },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "NaN price",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[1].Price = "NaN" },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "price beyond the column",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[1].Price = "1000000000000000" },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "negative price",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[1].Price = "-5.00" },
			wantErr: ErrInvalidPayload,
		},
		{
			name:       "order amounts do not fit the columns",
			serviceErr: fmt.Errorf("create order: %w", appshared.NewValidationError("lines[0]", "amount is too large")),
			wantErr:    ErrInvalidPayload,
			wantCreate: true,
		},
		{
			name:    "zero quantity",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[0].Quantity = 0 },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "negative quantity",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems[0].Quantity = -1 },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "missing order id",
			mutate:  func(o *shopify.ShopifyOrder) { o.ID = 0 },
			wantErr: ErrInvalidPayload,
		},
		{
			name:    "no line items",
			mutate:  func(o *shopify.ShopifyOrder) { o.LineItems = nil },
			wantErr: ErrInvalidPayload,
		},
		{
			name:       "concurrent import won the remote order constraint",
			serviceErr: remoteConstraintViolation(),
			wantCreate: true,
		},
		{
			name: "unique violation on another constraint",
			serviceErr: fmt.Errorf("create order: %w", &pgconn.PgError{
				Code: "23505", ConstraintName: "sales_orders_doc_number_key",
			}),
			wantPgErr:  "sales_orders_doc_number_key",
			wantCreate: true,
		},
		{
			name: "unique violation on the local mapping constraint",
			serviceErr: fmt.Errorf("create order mapping: %w", &pgconn.PgError{
				Code: "23505", ConstraintName: "connector_object_mappings_connection_id_local_entity_type_l_key",
			}),
			wantPgErr:  "connector_object_mappings_connection_id_local_entity_type_l_key",
			wantCreate: true,
		},
		{
			name:       "service failure",
			serviceErr: dbErr,
			wantErr:    dbErr,
			wantCreate: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mappings := standardMappings()
			if tc.mappings != nil {
				tc.mappings(mappings)
			}
			users := tc.users
			if users == nil {
				users = &fakeUsers{active: map[int64]bool{mpSystemUser: true}}
			}
			systemUser := mpSystemUser
			if tc.systemUser != 0 {
				systemUser = tc.systemUser
			}
			svc := &recordingService{err: tc.serviceErr}
			p := NewMarketplaceProcessor(discardLogger(), svc, mappings, users, systemUser)

			err := p.ProcessEvent(context.Background(), createdEvent(shopifyOrderPayload(t, tc.mutate)))

			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				if errors.Is(tc.wantErr, ErrInvalidPayload) {
					require.ErrorIs(t, err, outbox.ErrPermanent, "a payload error is never retried")
				}
			case tc.wantPgErr != "":
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr, "the unique violation must propagate")
				require.Equal(t, tc.wantPgErr, pgErr.ConstraintName)
			default:
				require.NoError(t, err)
			}
			if tc.wantCreate {
				require.Len(t, svc.calls, 1)
			} else {
				require.Empty(t, svc.calls, "nothing may be created")
			}
		})
	}
}

// TestMarketplaceOrderCreatedPermanence: errors no retry can fix are
// outbox.ErrPermanent; database errors are not, so the dispatcher retries.
func TestMarketplaceOrderCreatedPermanence(t *testing.T) {
	dbErr := errors.New("connection reset")
	run := func(m *fakeMappings, users *fakeUsers, systemUser int64, mutate func(*shopify.ShopifyOrder)) error {
		p := NewMarketplaceProcessor(discardLogger(), &recordingService{}, m, users, systemUser)
		return p.ProcessEvent(context.Background(), createdEvent(shopifyOrderPayload(t, mutate)))
	}
	active := func() *fakeUsers { return &fakeUsers{active: map[int64]bool{mpSystemUser: true}} }

	missing := standardMappings()
	delete(missing.rows, "product/555")
	require.ErrorIs(t, run(missing, active(), mpSystemUser, nil), outbox.ErrPermanent, "missing mapping")
	require.ErrorIs(t, run(standardMappings(), active(), 0, nil), outbox.ErrPermanent, "unset system user")
	require.ErrorIs(t, run(standardMappings(), &fakeUsers{active: map[int64]bool{}}, mpSystemUser, nil), outbox.ErrPermanent, "missing system user")
	require.ErrorIs(t, run(standardMappings(), active(), mpSystemUser, func(o *shopify.ShopifyOrder) { o.LineItems[0].Price = "x" }), outbox.ErrPermanent, "bad price")
	require.ErrorIs(t, run(standardMappings(), active(), mpSystemUser, func(o *shopify.ShopifyOrder) { o.LineItems[0].Price = "-1" }), outbox.ErrPermanent, "negative price")

	failing := standardMappings()
	failing.errs["customer/77"] = dbErr
	err := run(failing, active(), mpSystemUser, nil)
	require.ErrorIs(t, err, dbErr)
	require.NotErrorIs(t, err, outbox.ErrPermanent, "a database error must be retried")
	err = run(standardMappings(), &fakeUsers{err: dbErr}, mpSystemUser, nil)
	require.NotErrorIs(t, err, outbox.ErrPermanent, "a database error must be retried")
}

// TestMarketplaceOrderCreatedHappyPath: the request carries the mapped ids,
// the event company, the configured actor, rounded prices, and the order
// mapping for the Shopify order id.
func TestMarketplaceOrderCreatedHappyPath(t *testing.T) {
	mappings := standardMappings()
	users := &fakeUsers{active: map[int64]bool{mpSystemUser: true}}
	svc := &recordingService{}
	p := NewMarketplaceProcessor(discardLogger(), svc, mappings, users, mpSystemUser)

	require.NoError(t, p.ProcessEvent(context.Background(), createdEvent(shopifyOrderPayload(t, nil))))
	require.Len(t, svc.calls, 1)
	call := svc.calls[0]

	require.Equal(t, mpSystemUser, call.createdBy)
	require.Equal(t, []int64{mpSystemUser}, users.queried)
	require.Equal(t, ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"}, call.mapping)

	req := call.req
	require.Equal(t, mpCompany, req.CompanyID)
	require.Equal(t, int64(11), req.CustomerID)
	require.Equal(t, "IDR", req.Currency)
	require.NotNil(t, req.Notes)
	require.Equal(t, "#1001", *req.Notes)
	require.Len(t, req.Lines, 2)
	require.Equal(t, int64(21), req.Lines[0].ProductID)
	require.Equal(t, int64(22), req.Lines[1].ProductID)
	for _, l := range req.Lines {
		require.Equal(t, int64(31), l.FulfillmentWarehouseID)
		require.Equal(t, "EA", l.UOM)
	}
	require.Equal(t, 2.0, req.Lines[0].Quantity)
	require.Equal(t, 12.35, req.Lines[0].UnitPrice, "prices are rounded half-up to two decimals")
	require.Equal(t, 100.0, req.Lines[1].UnitPrice)

	for _, q := range mappings.queries {
		require.Equal(t, mpCompany, q.CompanyID)
		require.Equal(t, mpConnection, q.ConnectionID)
	}
}

// TestMarketplaceGuestCheckoutUsesGuestMapping: Customer.ID == 0 resolves
// the per-connection "guest" customer mapping.
func TestMarketplaceGuestCheckoutUsesGuestMapping(t *testing.T) {
	svc := &recordingService{}
	p := NewMarketplaceProcessor(discardLogger(), svc, standardMappings(), &fakeUsers{active: map[int64]bool{mpSystemUser: true}}, mpSystemUser)
	payload := shopifyOrderPayload(t, func(o *shopify.ShopifyOrder) { o.Customer = shopify.ShopifyCustomer{} })
	require.NoError(t, p.ProcessEvent(context.Background(), createdEvent(payload)))
	require.Len(t, svc.calls, 1)
	require.Equal(t, int64(12), svc.calls[0].req.CustomerID)
}

// captureHandler records log records at every level.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

// TestMarketplaceOrderUpdatedIsBoundedNoOp: updates are acknowledged with a
// Debug line and never reach the service, the mappings or the user check.
func TestMarketplaceOrderUpdatedIsBoundedNoOp(t *testing.T) {
	logs := &captureHandler{}
	svc := &recordingService{}
	mappings := standardMappings()
	users := &fakeUsers{active: map[int64]bool{mpSystemUser: true}}
	p := NewMarketplaceProcessor(slog.New(logs), svc, mappings, users, mpSystemUser)

	evt := createdEvent(shopifyOrderPayload(t, nil))
	evt.EventType = MarketplaceOrderUpdatedEvent
	require.NoError(t, p.ProcessEvent(context.Background(), evt))

	require.Empty(t, svc.calls)
	require.Empty(t, mappings.queries)
	require.Empty(t, users.queried)
	var found bool
	for _, r := range logs.records {
		if r.Message == "marketplace order update sync not supported" {
			require.Equal(t, slog.LevelDebug, r.Level)
			found = true
		}
	}
	require.True(t, found, "missing Debug log line")
}

// --- Service.CreateWithMapping ------------------------------------------

// TestCreateWithMappingWritesMappingInOrderTransaction: the mapping row is
// written inside the transaction that inserts the order, for the new order.
func TestCreateWithMappingWritesMappingInOrderTransaction(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	m := ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"}

	order, err := svc.CreateWithMapping(context.Background(), validOrderRequest(mpCompany, 5, orderLine(1, 1)), mpSystemUser, m)
	require.NoError(t, err)
	require.Len(t, repo.mappings, 1)
	got := repo.mappings[0]
	require.True(t, got.inTx, "the mapping must be written inside the order transaction")
	require.Equal(t, order.ID, got.orderID)
	require.Equal(t, mpCompany, got.companyID)
	require.Equal(t, m, got.mapping)
	require.Equal(t, mpSystemUser, repo.orders[order.ID].CreatedBy)
}

// TestCreateWithMappingPropagatesMappingError: a mapping insert failure fails
// the whole create (the transaction rolls back in Postgres).
func TestCreateWithMappingPropagatesMappingError(t *testing.T) {
	repo := newMemoryRepo()
	repo.mappingErr = remoteConstraintViolation()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	_, err := svc.CreateWithMapping(context.Background(), validOrderRequest(mpCompany, 5, orderLine(1, 1)), mpSystemUser,
		ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, MarketplaceRemoteMappingConstraint, pgErr.ConstraintName)
}

// TestCreateWithMappingValidatesFirst: an invalid request writes nothing.
func TestCreateWithMappingValidatesFirst(t *testing.T) {
	repo := newMemoryRepo()
	svc := NewService(repo, &mockCustomerRepo{}, &mockQuoteRepo{})
	req := validOrderRequest(mpCompany, 5, orderLine(1, 1))
	req.Currency = "RUPIAH"
	_, err := svc.CreateWithMapping(context.Background(), req, mpSystemUser,
		ExternalOrderMapping{ConnectionID: mpConnection, RemoteEntityType: "order", RemoteEntityID: "9001"})
	require.Error(t, err)
	require.Empty(t, repo.orders)
	require.Empty(t, repo.mappings)
}

// TestMarketplaceRemoteMappingConstraintName guards the pinned name against
// accidental edits: it is the Postgres auto-name of
// UNIQUE(connection_id, remote_entity_type, remote_entity_id), truncated to
// 63 bytes (see migrations/000109).
func TestMarketplaceRemoteMappingConstraintName(t *testing.T) {
	require.Equal(t, "connector_object_mappings_connection_id_remote_entity_type__key", MarketplaceRemoteMappingConstraint)
	require.LessOrEqual(t, len(MarketplaceRemoteMappingConstraint), 63)
	require.True(t, strings.Contains(MarketplaceRemoteMappingConstraint, "remote"))
}
