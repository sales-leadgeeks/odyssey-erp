package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Errors of the marketplace import. Each is returned wrapped together with
// outbox.ErrPermanent: no retry can fix it, so the dispatcher parks the event
// with its error instead of retrying. Database errors are returned without
// ErrPermanent and are retried.
var (
	// ErrMappingMissing reports a remote customer, product or the default
	// warehouse with no connector_object_mappings row for the connection.
	ErrMappingMissing = errors.New("marketplace import: no mapping for remote object")
	// ErrConfiguration reports a worker system user (WORKER_SYSTEM_USER_ID)
	// that is unset, missing or inactive.
	ErrConfiguration = errors.New("marketplace import: configuration error")
	// ErrInvalidPayload reports a marketplace order the import cannot read: no
	// order id, no lines, an unparseable price or a quantity below one.
	ErrInvalidPayload = errors.New("marketplace import: invalid order payload")
)

// MarketplaceRemoteMappingConstraint is the name Postgres gave
// UNIQUE(connection_id, remote_entity_type, remote_entity_id) on
// connector_object_mappings (migrations/000109, auto-named and truncated to
// 63 bytes; looked up with
// SELECT conname FROM pg_constraint WHERE conrelid = 'connector_object_mappings'::regclass AND contype = 'u').
// A unique violation on exactly this constraint while writing an order's
// mapping means a concurrent import already imported the remote order.
const MarketplaceRemoteMappingConstraint = "connector_object_mappings_connection_id_remote_entity_type__key"

// Entity types of connector_object_mappings rows the import reads and writes.
const (
	// SalesOrderMappingEntityType is the local entity type of an imported
	// order's mapping (local_entity_id = sales_orders.id).
	SalesOrderMappingEntityType = "sales_order"

	remoteOrderEntityType     = "order"     // remote_entity_id = Shopify order id
	remoteCustomerEntityType  = "customer"  // remote_entity_id = Shopify customer id, or guestCustomerRemoteID
	remoteProductEntityType   = "product"   // remote_entity_id = Shopify variant id
	remoteWarehouseEntityType = "warehouse" // remote_entity_id = defaultWarehouseRemoteID

	// guestCustomerRemoteID is the remote id of the customer mapping used
	// for guest checkouts (Shopify Customer.ID == 0), one per connection.
	guestCustomerRemoteID = "guest"
	// defaultWarehouseRemoteID names the connection's fulfillment warehouse
	// mapping.
	defaultWarehouseRemoteID = "default"
)

type ObjectMappingQuery struct {
	CompanyID        int64
	ConnectionID     int64
	RemoteEntityType string
	RemoteEntityID   string
}

// ObjectMappingReader looks up one connector_object_mappings row. A missing
// row is pgx.ErrNoRows.
type ObjectMappingReader interface {
	GetObjectMappingByRemote(ctx context.Context, query ObjectMappingQuery) (connectors.ObjectMapping, error)
}

// ExternalOrderMapping names the remote object a new sales order is mapped
// to (connector_object_mappings, local entity type "sales_order").
type ExternalOrderMapping struct {
	ConnectionID     int64
	RemoteEntityType string
	RemoteEntityID   string
}

// MarketplaceOrderCreator creates an order and its mapping in one
// transaction (*Service).
type MarketplaceOrderCreator interface {
	CreateWithMapping(ctx context.Context, req CreateSalesOrderRequest, createdBy int64, m ExternalOrderMapping) (*SalesOrder, error)
}

// SystemUserChecker reports whether a user exists and is active
// (app.SystemUserChecker). A missing user is (false, nil).
type SystemUserChecker interface {
	UserIsActive(ctx context.Context, userID int64) (bool, error)
}

// MarketplaceProcessor handles CanonicalEvents produced by commerce connectors (like Shopify).
type MarketplaceProcessor struct {
	logger       *slog.Logger
	service      MarketplaceOrderCreator
	mapping      ObjectMappingReader
	users        SystemUserChecker
	systemUserID int64
	now          func() time.Time
}

// NewMarketplaceProcessor builds the import. systemUserID is the worker
// system user (WORKER_SYSTEM_USER_ID) recorded as the creator of imported
// orders; users verifies it before every import.
func NewMarketplaceProcessor(logger *slog.Logger, service MarketplaceOrderCreator, mapping ObjectMappingReader, users SystemUserChecker, systemUserID int64) *MarketplaceProcessor {
	return &MarketplaceProcessor{
		logger:       logger,
		service:      service,
		mapping:      mapping,
		users:        users,
		systemUserID: systemUserID,
		now:          time.Now,
	}
}

// SetClock replaces the clock that dates imported orders (time.Now by
// default).
func (p *MarketplaceProcessor) SetClock(now func() time.Time) { p.now = now }

// RegisterOutboxHandlers connects Marketplace logic to shared outbox events.
//
// Not registered by the worker; re-enabling = remove the hold (see
// ParkMarketplaceImport) and register this.
func RegisterOutboxHandlers(dispatcher OutboxRegistrar, processor *MarketplaceProcessor) {
	handler := func(ctx context.Context, event outbox.Event) error {
		canonical := &connectors.CanonicalEvent{
			CompanyID:     event.CompanyID,
			ConnectionID:  event.AggregateID,
			EventType:     event.EventType,
			CorrelationID: event.CorrelationID.String(),
			Payload:       []byte(event.Payload),
		}
		return processor.ProcessEvent(ctx, canonical)
	}

	dispatcher.Register(MarketplaceOrderCreatedEvent, handler)
	dispatcher.Register(MarketplaceOrderUpdatedEvent, handler)
}

// ProcessEvent consumes a canonical event from the integration layer.
func (p *MarketplaceProcessor) ProcessEvent(ctx context.Context, evt *connectors.CanonicalEvent) error {
	switch evt.EventType {
	case MarketplaceOrderCreatedEvent:
		p.logger.Info("processing marketplace event",
			slog.String("event_type", evt.EventType),
			slog.String("correlation_id", evt.CorrelationID),
		)
		return p.handleOrderCreated(ctx, evt)
	case MarketplaceOrderUpdatedEvent:
		return p.handleOrderUpdated(ctx, evt)
	default:
		return fmt.Errorf("marketplace_processor: unsupported event type: %s", evt.EventType)
	}
}

func permanent(kind error, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %w", kind, fmt.Sprintf(format, args...), outbox.ErrPermanent)
}

// handleOrderCreated imports a marketplace order once. It never substitutes
// a default for anything it cannot resolve:
//   - an order already mapped for the connection (remote type "order") is
//     skipped; a concurrent import that maps it first makes the mapping
//     insert fail on MarketplaceRemoteMappingConstraint, which rolls this
//     order back and is treated as already imported;
//   - the customer (or the connection's "guest" customer), every line's
//     variant and the connection's default warehouse must be mapped
//     (ErrMappingMissing otherwise);
//   - the worker system user must be set, exist and be active
//     (ErrConfiguration otherwise).
//
// The order and its mapping are written in one transaction.
func (p *MarketplaceProcessor) handleOrderCreated(ctx context.Context, evt *connectors.CanonicalEvent) error {
	var shopifyOrder shopify.ShopifyOrder
	if err := json.Unmarshal(evt.Payload, &shopifyOrder); err != nil {
		return permanent(ErrInvalidPayload, "unmarshal shopify order: %v", err)
	}
	if shopifyOrder.ID <= 0 {
		return permanent(ErrInvalidPayload, "order has no id")
	}
	if len(shopifyOrder.LineItems) == 0 {
		return permanent(ErrInvalidPayload, "order %d has no line items", shopifyOrder.ID)
	}
	remoteOrderID := strconv.FormatInt(shopifyOrder.ID, 10)

	lookup := func(entityType, remoteID string) (int64, error) {
		m, err := p.mapping.GetObjectMappingByRemote(ctx, ObjectMappingQuery{
			CompanyID:        evt.CompanyID,
			ConnectionID:     evt.ConnectionID,
			RemoteEntityType: entityType,
			RemoteEntityID:   remoteID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, permanent(ErrMappingMissing, "%s %q on connection %d of company %d", entityType, remoteID, evt.ConnectionID, evt.CompanyID)
		}
		if err != nil {
			return 0, fmt.Errorf("marketplace import: look up %s mapping %q: %w", entityType, remoteID, err)
		}
		return m.LocalEntityID, nil
	}

	// 1. Dedupe on the Shopify order id.
	existingID, err := lookup(remoteOrderEntityType, remoteOrderID)
	switch {
	case err == nil:
		p.logger.Info("marketplace order already imported",
			slog.String("remote_order_id", remoteOrderID), slog.Int64("sales_order_id", existingID))
		return nil
	case !errors.Is(err, ErrMappingMissing):
		return err
	}

	// 2. The actor every imported order records.
	if p.systemUserID <= 0 {
		return permanent(ErrConfiguration, "worker system user is not configured (WORKER_SYSTEM_USER_ID)")
	}
	active, err := p.users.UserIsActive(ctx, p.systemUserID)
	if err != nil {
		return fmt.Errorf("marketplace import: check worker system user %d: %w", p.systemUserID, err)
	}
	if !active {
		return permanent(ErrConfiguration, "worker system user %d (WORKER_SYSTEM_USER_ID) does not exist or is inactive", p.systemUserID)
	}

	// 3. Customer, warehouse and products, all mapped.
	customerRemoteID := guestCustomerRemoteID
	if shopifyOrder.Customer.ID != 0 {
		customerRemoteID = strconv.FormatInt(shopifyOrder.Customer.ID, 10)
	}
	customerID, err := lookup(remoteCustomerEntityType, customerRemoteID)
	if err != nil {
		return err
	}
	warehouseID, err := lookup(remoteWarehouseEntityType, defaultWarehouseRemoteID)
	if err != nil {
		return err
	}

	lines := make([]CreateSalesOrderLineReq, 0, len(shopifyOrder.LineItems))
	for i, item := range shopifyOrder.LineItems {
		if item.Quantity <= 0 {
			return permanent(ErrInvalidPayload, "order %d line %d: quantity %d", shopifyOrder.ID, i+1, item.Quantity)
		}
		price, err := strconv.ParseFloat(item.Price, 64)
		if err != nil {
			return permanent(ErrInvalidPayload, "order %d line %d: price %q: %v", shopifyOrder.ID, i+1, item.Price, err)
		}
		// Round2 turns NaN, infinities and out-of-range values into 0, which
		// would import the line as free; a negative price is refused by the
		// column's CHECK on every attempt, so it is not worth retrying.
		if price < 0 || math.IsNaN(price) || math.IsInf(price, 0) || price > shared.MaxAmount {
			return permanent(ErrInvalidPayload, "order %d line %d: price %q is out of range", shopifyOrder.ID, i+1, item.Price)
		}
		productID, err := lookup(remoteProductEntityType, strconv.FormatInt(item.VariantID, 10))
		if err != nil {
			return err
		}
		desc := item.Title
		lines = append(lines, CreateSalesOrderLineReq{
			ProductID:              productID,
			FulfillmentWarehouseID: warehouseID,
			Description:            &desc,
			Quantity:               float64(item.Quantity),
			UOM:                    "EA",
			UnitPrice:              shared.Round2(price),
			LineOrder:              i + 1,
		})
	}

	// 4. The order and its mapping, in one transaction.
	notes := shopifyOrder.Name
	req := CreateSalesOrderRequest{
		CompanyID:  evt.CompanyID,
		CustomerID: customerID,
		OrderDate:  p.now(),
		Currency:   shopifyOrder.Currency,
		Lines:      lines,
		Notes:      &notes,
	}
	order, err := p.service.CreateWithMapping(ctx, req, p.systemUserID, ExternalOrderMapping{
		ConnectionID:     evt.ConnectionID,
		RemoteEntityType: remoteOrderEntityType,
		RemoteEntityID:   remoteOrderID,
	})
	if isRemoteMappingConflict(err) {
		p.logger.Info("marketplace order already imported by a concurrent import",
			slog.String("remote_order_id", remoteOrderID))
		return nil
	}
	if errors.Is(err, appshared.ErrValidation) || errors.Is(err, customers.ErrInactive) {
		// The order fails validation (for example its amounts do not fit the
		// columns); a retry cannot fix it.
		return permanent(ErrInvalidPayload, "order %s: %v", remoteOrderID, err)
	}
	if err != nil {
		return fmt.Errorf("marketplace import: create sales order for remote order %s: %w", remoteOrderID, err)
	}

	p.logger.Info("marketplace order created in odyssey",
		slog.String("remote_order_id", remoteOrderID), slog.Int64("sales_order_id", order.ID))
	return nil
}

// isRemoteMappingConflict reports a unique violation on exactly
// MarketplaceRemoteMappingConstraint.
func isRemoteMappingConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == MarketplaceRemoteMappingConstraint
}

// handleOrderUpdated acknowledges an update without acting on it: update
// sync is a later feature. It is bounded so updates never back up.
func (p *MarketplaceProcessor) handleOrderUpdated(ctx context.Context, _ *connectors.CanonicalEvent) error {
	p.logger.DebugContext(ctx, "marketplace order update sync not supported")
	return nil
}
