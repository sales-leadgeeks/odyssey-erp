//go:build integration

package e2e

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/marketplace"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
)

// The TestSalesScopeMarketplace suites drive the import of an order of a shop
// (marketplace.Importer) against the real SQL: dedupe on the Shopify order id,
// no fallbacks for unmapped references, and one order per remote order under
// concurrency. The worker around it is tested in cmd/odyssey.
// Like the other o2c suites they must not call t.Parallel() and run with -p 1.

const (
	mpShopifyOrderID  = int64(880001)
	mpShopifyCustomer = int64(770001)
	mpShopifyVariant  = int64(550001)
)

// marketplaceImport is one company B connection with its mappings and the
// processor under test.
type marketplaceImport struct {
	fixture      o2cFixture
	connectionID int64
	importer     *marketplace.Importer
}

// newMarketplaceImport creates a Shopify connection for company B, maps the
// customer, the variant (to B's product) and the default warehouse, and
// builds the processor with B's user as the worker system user. skip names
// remote objects ("customer", "product", "warehouse") left unmapped.
func newMarketplaceImport(t *testing.T, p *pgxpool.Pool, f o2cFixture, skip ...string) marketplaceImport {
	t.Helper()
	ctx := context.Background()
	b := f.B
	var connectionID int64
	require.NoError(t, p.QueryRow(ctx,
		`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status)
		 VALUES($1,'shopify','ecommerce','Marketplace import integration','vault:none','healthy') RETURNING id`,
		b.ID).Scan(&connectionID))

	// The unit of the product becomes that of the line, which has room for 20 characters.
	_, err := p.Exec(ctx, `UPDATE units SET code=RIGHT(code,20) WHERE id=(SELECT unit_id FROM products WHERE id=$1)`, b.ProductID)
	require.NoError(t, err)

	skipped := map[string]bool{}
	for _, s := range skip {
		skipped[s] = true
	}
	mapRemote := func(localType string, localID int64, remoteType, remoteID string) {
		if skipped[remoteType] {
			return
		}
		_, err := p.Exec(ctx,
			`INSERT INTO connector_object_mappings(company_id,connection_id,local_entity_type,local_entity_id,remote_entity_type,remote_entity_id)
			 VALUES($1,$2,$3,$4,$5,$6)`, b.ID, connectionID, localType, localID, remoteType, remoteID)
		require.NoError(t, err)
	}
	mapRemote("customer", b.CustomerID, "customer", strconv.FormatInt(mpShopifyCustomer, 10))
	mapRemote("product", b.ProductID, "product", strconv.FormatInt(mpShopifyVariant, 10))
	mapRemote("warehouse", b.WarehouseID, "warehouse", "default")

	return marketplaceImport{fixture: f, connectionID: connectionID, importer: newImporter(p, f, marketplace.NewRecords(p))}
}

func newImporter(p *pgxpool.Pool, f o2cFixture, records marketplace.Records) *marketplace.Importer {
	return marketplace.NewImporter(f.sales, records, app.NewSystemUserChecker(p), f.B.UserID)
}

// barrierRecords delays every dedupe ("order") lookup until n lookups have
// run, so n concurrent imports all pass the dedupe read before any writes.
type barrierRecords struct {
	marketplace.Records
	mu      sync.Mutex
	left    int
	arrived sync.WaitGroup
}

func (b *barrierRecords) Mapped(ctx context.Context, companyID, connectionID int64, kind, remoteID string) (int64, error) {
	id, err := b.Records.Mapped(ctx, companyID, connectionID, kind, remoteID)
	b.mu.Lock()
	first := kind == "order" && b.left > 0
	if first {
		b.left--
	}
	b.mu.Unlock()
	if first {
		b.arrived.Done()
		b.arrived.Wait()
	}
	return id, err
}

func (m marketplaceImport) run() (marketplace.Taken, error) {
	return m.importer.Import(context.Background(), m.fixture.B.ID, m.connectionID, connectors.ShopOrder{
		ID: strconv.FormatInt(mpShopifyOrderID, 10), Name: "#1001", Currency: "IDR", OrderedAt: m.fixture.B.DocDate, Total: "24.70", Tax: "0.00", CustomerID: strconv.FormatInt(mpShopifyCustomer, 10),
		Lines: []connectors.ShopLine{{ID: "1", VariantID: strconv.FormatInt(mpShopifyVariant, 10), Title: "Widget", Ordered: 2, Quantity: 2, Price: "12.35", Discount: "0.00"}},
	}, marketplace.Terms{}, nil)
}

// counts returns the company's sales orders and the connection's order
// mappings.
func (m marketplaceImport) counts(t *testing.T, p *pgxpool.Pool) (salesOrders, orderMappings int) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, m.fixture.B.ID).Scan(&salesOrders))
	require.NoError(t, p.QueryRow(ctx,
		`SELECT COUNT(*) FROM connector_object_mappings WHERE connection_id=$1 AND remote_entity_type='order'`,
		m.connectionID).Scan(&orderMappings))
	return salesOrders, orderMappings
}

// TestSalesScopeMarketplaceImportIsIdempotent: the second import of the same
// Shopify order is a no-op; the one order carries the mapped references and
// the system user, and its mapping points at it.
func TestSalesScopeMarketplaceImportIsIdempotent(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	m := newMarketplaceImport(t, p, f)

	first, err := m.run()
	require.NoError(t, err)
	again, err := m.run()
	require.NoError(t, err, "it is already imported")
	require.Equal(t, first.SalesOrderID, again.SalesOrderID)

	so, maps := m.counts(t, p)
	require.Equal(t, 1, so, "exactly one sales order")
	require.Equal(t, 1, maps, "exactly one order mapping")

	var orderID, customerID, createdBy, productID, warehouseID int64
	var unitPrice float64
	require.NoError(t, p.QueryRow(ctx,
		`SELECT so.id, so.customer_id, so.created_by, sol.product_id, sol.fulfillment_warehouse_id, sol.unit_price::float8
		 FROM sales_orders so JOIN sales_order_lines sol ON sol.sales_order_id = so.id
		 WHERE so.company_id=$1`, f.B.ID).Scan(&orderID, &customerID, &createdBy, &productID, &warehouseID, &unitPrice))
	require.Equal(t, f.B.CustomerID, customerID)
	require.Equal(t, f.B.UserID, createdBy)
	require.Equal(t, f.B.ProductID, productID)
	require.Equal(t, f.B.WarehouseID, warehouseID)
	require.Equal(t, 12.35, unitPrice)

	var localType string
	var localID int64
	require.NoError(t, p.QueryRow(ctx,
		`SELECT local_entity_type, local_entity_id FROM connector_object_mappings
		 WHERE connection_id=$1 AND remote_entity_type='order' AND remote_entity_id=$2`,
		m.connectionID, strconv.FormatInt(mpShopifyOrderID, 10)).Scan(&localType, &localID))
	require.Equal(t, "sales_order", localType)
	require.Equal(t, orderID, localID)
}

// TestSalesScopeMarketplaceImportRefusesUnmappedReferences: a missing
// customer, product or warehouse mapping creates nothing and fails
// permanently.
func TestSalesScopeMarketplaceImportRefusesUnmappedReferences(t *testing.T) {
	for _, missing := range []string{"customer", "product", "warehouse"} {
		t.Run(missing, func(t *testing.T) {
			p, f := newO2CFixture(t)
			m := newMarketplaceImport(t, p, f, missing)

			_, err := m.run()
			require.ErrorIs(t, err, marketplace.ErrMappingMissing)
			var trouble *marketplace.Trouble
			require.ErrorAs(t, err, &trouble, "somebody has to map it")

			so, maps := m.counts(t, p)
			require.Zero(t, so, "no sales order may be created")
			require.Zero(t, maps, "no order mapping may be created")
		})
	}
}

// TestSalesScopeMarketplaceImportRemoteConstraintName: the pinned constraint
// is the remote-object unique constraint of the migrated schema.
func TestSalesScopeMarketplaceImportRemoteConstraintName(t *testing.T) {
	p, _ := newO2CFixture(t)
	var def string
	require.NoError(t, p.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid = 'connector_object_mappings'::regclass AND contype = 'u' AND conname = $1`,
		orders.MarketplaceRemoteMappingConstraint).Scan(&def))
	require.Equal(t, "UNIQUE (connection_id, remote_entity_type, remote_entity_id)", def)
}

// TestSalesScopeMarketplaceConcurrentImportsCreateOneOrder: two imports of
// the same Shopify order that both pass the dedupe read yield exactly one
// order and one mapping; the loser hits the remote mapping constraint, rolls
// its order back and reports success. barrierRecords holds both imports at
// the dedupe read until both have done it.
func TestSalesScopeMarketplaceConcurrentImportsCreateOneOrder(t *testing.T) {
	p, f := newO2CFixture(t)
	m := newMarketplaceImport(t, p, f)
	barrier := &barrierRecords{Records: marketplace.NewRecords(p), left: 2}
	barrier.arrived.Add(2)
	m.importer = newImporter(p, f, barrier)

	start := make(chan struct{})
	errs := make([]error, 2)
	taken := make([]marketplace.Taken, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			taken[i], errs[i] = m.run()
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "import %d", i)
	}
	require.Equal(t, taken[0].SalesOrderID, taken[1].SalesOrderID)
	so, maps := m.counts(t, p)
	require.Equal(t, 1, so, "exactly one sales order")
	require.Equal(t, 1, maps, "exactly one order mapping")
}
