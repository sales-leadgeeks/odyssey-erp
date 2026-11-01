//go:build integration

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// o2cCompany is one tenant of the order-to-cash audit suites: its own branch,
// warehouse, customer and a product owned by the company, plus the user whose
// session has the company active.
type o2cCompany struct {
	ID          int64
	BranchID    int64
	WarehouseID int64
	CustomerID  int64
	ProductID   int64 // products.company_id = ID
	UserID      int64

	// DocDate is the order and delivery date the builders use. Sales order
	// numbers (SO-YYMM-SEQ) and delivery numbers (DO-YYYYMM-SEQ) carry no
	// company but are globally unique, while their sequences restart per
	// company and month, so a second company numbering in the same month
	// collides. Each fixture company therefore documents in a month nobody
	// else has used (see o2cFreeDocMonth).
	DocDate time.Time

	// SessionUserID and SessionCompanyID are the values the session stores
	// (shared.Session keeps strings): sess.SetUser(SessionUserID) and
	// sess.Set("company_id", SessionCompanyID).
	SessionUserID    string
	SessionCompanyID string
}

// o2cFixture is two companies on top of newRC11Fixture. A is the rc11
// company (its customer, product, warehouse and admin user); B is created
// here with the same shape. SharedProductID is a product with
// company_id IS NULL (shared between companies by the S2 decision).
//
// Like the rc11 suites, the o2c suites must not call t.Parallel() and run
// with -p 1: they share the ledger rows newRC11Fixture looks up or inserts.
type o2cFixture struct {
	RC11            rc11Fixture
	A, B            o2cCompany
	SharedProductID int64

	sales    *orders.Service
	delivery *deliveryorders.Service
	ar       *ar.Service
}

// o2cLine is one sales order line for createSalesOrder.
type o2cLine struct {
	ProductID int64
	Qty       float64
	UnitPrice float64
}

// newO2CFixture opens PG_DSN (skipping when unset, through newRC11Fixture) and
// returns the pool with the two-company fixture and the real services the
// builders go through. Delivery runs without an inventory client and AR with
// the ledger hooks, as rc11_ar_integration_test.go does.
func newO2CFixture(t *testing.T) (*pgxpool.Pool, o2cFixture) {
	t.Helper()
	p, rc := newRC11Fixture(t)
	ctx := context.Background()
	f := o2cFixture{RC11: rc}

	scan := func(dst *int64, sql string, args ...any) {
		t.Helper()
		require.NoError(t, p.QueryRow(ctx, sql, args...).Scan(dst), sql)
	}
	company := func(id int64, branchID int64, userID int64, warehouseID, customerID, productID int64) o2cCompany {
		return o2cCompany{
			ID: id, BranchID: branchID, WarehouseID: warehouseID, CustomerID: customerID, ProductID: productID, UserID: userID,
			SessionUserID: strconv.FormatInt(userID, 10), SessionCompanyID: strconv.FormatInt(id, 10),
		}
	}
	f.A = company(rc.CompanyID, rc.BranchID, rc.AdminID, rc.WarehouseID, rc.CustomerID, rc.ProductID)

	suffix := rc.Suffix
	var b o2cCompany
	scan(&b.ID, `INSERT INTO companies(code,name,base_currency) VALUES($1,'O2C company B','IDR') RETURNING id`, "O2CB-"+suffix)
	scan(&b.BranchID, `INSERT INTO branches(company_id,code,name) VALUES($1,$2,'O2C B branch') RETURNING id`, b.ID, "O2CBR-"+suffix)
	scan(&b.UserID, `INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, "o2c-b-"+suffix+"@example.test")
	scan(&b.WarehouseID, `INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'O2C B wh') RETURNING id`, b.BranchID, "O2CWH-"+suffix)
	scan(&b.CustomerID, `INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'O2C B customer',$2,$3) RETURNING id`, "O2CC-"+suffix, b.ID, b.UserID)

	var categoryID, unitID int64
	scan(&categoryID, `INSERT INTO categories(code,name,company_id) VALUES($1,'O2C cat',$2) RETURNING id`, "O2CCAT-"+suffix, b.ID)
	scan(&unitID, `INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "O2CU-"+suffix)
	scan(&b.ProductID, `INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'O2C B widget',$2,$3,100,$4) RETURNING id`, "O2CSKU-B-"+suffix, categoryID, unitID, b.ID)
	scan(&f.SharedProductID, `INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'O2C shared widget',$2,$3,100,NULL) RETURNING id`, "O2CSKU-N-"+suffix, categoryID, unitID)
	f.B = company(b.ID, b.BranchID, b.UserID, b.WarehouseID, b.CustomerID, b.ProductID)

	f.A.DocDate = o2cFreeDocMonth(t, p, time.Time{})
	f.B.DocDate = o2cFreeDocMonth(t, p, f.A.DocDate)

	f.sales = orders.NewService(orders.NewRepository(p), customers.NewRepository(p), quotations.NewRepository(p))
	f.delivery = deliveryorders.NewService(deliveryorders.NewRepository(p))
	f.ar = ar.NewService(ar.NewRepository(p))
	f.ar.SetAccountingService(rc11LedgerHooks(p))
	f.ar.SetAuditLogger(shared.NewAuditLogger(p))
	return p, f
}

// o2cFreeDocMonth returns the first day of the first month from January 2100
// whose sales order (SO-YYMM-) and delivery (DO-YYYYMM-) numbers are unused
// and that differs from taken.
func o2cFreeDocMonth(t *testing.T, p *pgxpool.Pool, taken time.Time) time.Time {
	t.Helper()
	for m := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC); m.Year() < 2900; m = m.AddDate(0, 1, 0) {
		if m.Equal(taken) {
			continue
		}
		var used bool
		require.NoError(t, p.QueryRow(context.Background(),
			`SELECT EXISTS(SELECT 1 FROM sales_orders WHERE doc_number LIKE $1)
			     OR EXISTS(SELECT 1 FROM delivery_orders WHERE doc_number LIKE $2)`,
			"SO-"+m.Format("0601")+"-%", "DO-"+m.Format("200601")+"-%").Scan(&used))
		if !used {
			return m
		}
	}
	t.Fatal("no free document month left for the o2c fixture")
	return time.Time{}
}

// Session returns a session for the company's user with the company active,
// the form the handlers read (shared.ContextWithSession).
func (c o2cCompany) Session(t *testing.T) *shared.Session {
	t.Helper()
	sessions := shared.NewSessionManager(nil, "odyssey_session", "o2c-secret", time.Hour, false)
	sess, err := sessions.Load(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil))
	require.NoError(t, err)
	sess.SetUser(c.SessionUserID)
	sess.Set("company_id", c.SessionCompanyID)
	return sess
}

// createSalesOrder creates a sales order for the company's customer through
// the sales service and confirms it. Each line is fulfilled from the
// company's warehouse. It returns the order id and its line ids in line order.
func (f o2cFixture) createSalesOrder(t *testing.T, p *pgxpool.Pool, c o2cCompany, lines ...o2cLine) (int64, []int64) {
	t.Helper()
	require.NotEmpty(t, lines, "a sales order needs at least one line")
	ctx := context.Background()
	req := orders.CreateSalesOrderRequest{
		CompanyID: c.ID, CustomerID: c.CustomerID, OrderDate: c.DocDate, Currency: "IDR",
	}
	for i, l := range lines {
		req.Lines = append(req.Lines, orders.CreateSalesOrderLineReq{
			ProductID: l.ProductID, FulfillmentWarehouseID: c.WarehouseID, Quantity: l.Qty,
			UOM: "EA", UnitPrice: l.UnitPrice, LineOrder: i + 1,
		})
	}
	so, err := f.sales.Create(ctx, req, c.UserID)
	require.NoError(t, err)
	_, err = f.sales.Confirm(ctx, c.ID, so.ID, c.UserID)
	require.NoError(t, err)

	rows, err := p.Query(ctx, `SELECT id FROM sales_order_lines WHERE sales_order_id=$1 ORDER BY line_order, id`, so.ID)
	require.NoError(t, err)
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, ids, len(lines))
	return so.ID, ids
}

// createDeliveryOrder creates a DRAFT delivery order for the sales order
// through the delivery service. lineQty maps sales order line id to the
// quantity to deliver.
func (f o2cFixture) createDeliveryOrder(t *testing.T, p *pgxpool.Pool, c o2cCompany, soID int64, lineQty map[int64]float64) int64 {
	t.Helper()
	ctx := context.Background()
	soLineIDs := make([]int64, 0, len(lineQty))
	for id := range lineQty {
		soLineIDs = append(soLineIDs, id)
	}
	sort.Slice(soLineIDs, func(i, j int) bool { return soLineIDs[i] < soLineIDs[j] })

	req := deliveryorders.CreateRequest{
		CompanyID: c.ID, SalesOrderID: soID, WarehouseID: c.WarehouseID, DeliveryDate: c.DocDate,
	}
	for i, id := range soLineIDs {
		var productID int64
		require.NoError(t, p.QueryRow(ctx, `SELECT product_id FROM sales_order_lines WHERE id=$1 AND sales_order_id=$2`, id, soID).Scan(&productID))
		req.Lines = append(req.Lines, deliveryorders.CreateLineReq{
			SalesOrderLineID: id, ProductID: productID, QuantityToDeliver: lineQty[id], LineOrder: i + 1,
		})
	}
	do, err := f.delivery.Create(ctx, req, c.UserID)
	require.NoError(t, err)
	return do.ID
}

// deliverDeliveryOrder takes a DRAFT delivery order to DELIVERED through the
// delivery service (confirm, in transit, delivered).
func (f o2cFixture) deliverDeliveryOrder(t *testing.T, c o2cCompany, doID int64) {
	t.Helper()
	ctx := context.Background()
	_, err := f.delivery.Confirm(ctx, doID, c.ID, c.UserID)
	require.NoError(t, err)
	_, err = f.delivery.MarkInTransit(ctx, doID, c.ID, deliveryorders.MarkInTransitRequest{UpdatedBy: c.UserID})
	require.NoError(t, err)
	_, err = f.delivery.MarkDelivered(ctx, doID, c.ID, deliveryorders.MarkDeliveredRequest{DeliveredAt: time.Now(), UpdatedBy: c.UserID})
	require.NoError(t, err)
}

// createARInvoice creates a total-only invoice for the customer through the AR
// service and posts it (POSTED, journal written through the ledger hooks).
func (f o2cFixture) createARInvoice(t *testing.T, c o2cCompany, customerID int64, total float64) int64 {
	t.Helper()
	ctx := context.Background()
	inv, err := f.ar.CreateARInvoice(ctx, c.ID, ar.CreateARInvoiceInput{
		CustomerID: customerID, Currency: "IDR", Total: total,
		DueDate: time.Now().AddDate(0, 0, 30), CreatedBy: c.UserID,
	})
	require.NoError(t, err)
	require.NoError(t, f.ar.PostARInvoice(ctx, c.ID, ar.PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: c.UserID}))
	return inv.ID
}

// createReturn creates a DRAFT return of the whole delivered quantity of every
// line of the DELIVERED delivery order doID, restocking into the company's
// warehouse, and returns the return delivery order id.
//
// Unlike the other builders this one inserts with SQL instead of
// Service.CreateReturnDeliveryOrder: that method commits the return and then
// re-reads it through repository.getReturnLines, whose query selects
// products.code (the column is products.sku), so every call returns
// "column p.code does not exist" after the rows are already written. The
// inserts below are the same two statements the service issues; switch back
// to the service once getReturnLines is fixed. The delivery order itself is
// read through the real service.
func (f o2cFixture) createReturn(t *testing.T, p *pgxpool.Pool, c o2cCompany, doID int64) int64 {
	t.Helper()
	ctx := context.Background()
	do, err := f.delivery.GetByID(ctx, doID, c.ID)
	require.NoError(t, err)
	require.NotEmpty(t, do.Lines)

	var rdoID int64
	number := fmt.Sprintf("RDO-O2C-%d-%d", doID, time.Now().UnixNano())
	require.NoError(t, p.QueryRow(ctx, `INSERT INTO return_delivery_orders(number,company_id,customer_id,original_delivery_order_id,warehouse_id,return_date,status,reason,created_by)
		VALUES($1,$2,$3,$4,$5,CURRENT_DATE,'DRAFT','o2c fixture return',$6) RETURNING id`,
		number, c.ID, do.CustomerID, doID, c.WarehouseID, c.UserID).Scan(&rdoID))
	for i, l := range do.Lines {
		_, err := p.Exec(ctx, `INSERT INTO return_delivery_order_lines(return_delivery_order_id,delivery_order_line_id,product_id,quantity_returned,unit_price,restock_warehouse_id,line_order)
			VALUES($1,$2,$3,$4,$5,$6,$7)`, rdoID, l.ID, l.ProductID, l.QuantityDelivered, l.UnitPrice, c.WarehouseID, i+1)
		require.NoError(t, err)
	}
	return rdoID
}

// TestO2CFixtureSmoke exercises every builder once so the fixture is proven
// against a migrated database before the audit suites depend on it.
func TestO2CFixtureSmoke(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()

	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		require.NoError(t, p.QueryRow(ctx, sql, args...).Scan(&n), sql)
		return n
	}

	// Two distinct companies, each with its own branch, warehouse, customer
	// and company-owned product; a user per company with the company in
	// session form.
	require.NotEqual(t, f.A.ID, f.B.ID)
	for _, c := range []o2cCompany{f.A, f.B} {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM branches WHERE id=$1 AND company_id=$2`, c.BranchID, c.ID))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$1 AND b.company_id=$2`, c.WarehouseID, c.ID))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM customers WHERE id=$1 AND company_id=$2`, c.CustomerID, c.ID))
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM products WHERE id=$1 AND company_id=$2`, c.ProductID, c.ID))
		sess := c.Session(t)
		require.Equal(t, strconv.FormatInt(c.UserID, 10), sess.User())
		require.Equal(t, strconv.FormatInt(c.ID, 10), sess.Get("company_id"))
	}
	require.NotEqual(t, f.A.UserID, f.B.UserID)
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM products WHERE id=$1 AND company_id IS NULL`, f.SharedProductID))

	// Sales order: CONFIRMED, one id per line, in company B.
	soID, lineIDs := f.createSalesOrder(t, p, f.B,
		o2cLine{ProductID: f.B.ProductID, Qty: 5, UnitPrice: 100},
		o2cLine{ProductID: f.B.ProductID, Qty: 3, UnitPrice: 50})
	require.Len(t, lineIDs, 2)
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM sales_orders WHERE id=$1 AND company_id=$2 AND status='CONFIRMED'`, soID, f.B.ID))

	// Delivery order: DRAFT, then DELIVERED, then a return of it.
	doID := f.createDeliveryOrder(t, p, f.B, soID, map[int64]float64{lineIDs[0]: 2, lineIDs[1]: 1})
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM delivery_orders WHERE id=$1 AND company_id=$2 AND status='DRAFT'`, doID, f.B.ID))
	f.deliverDeliveryOrder(t, f.B, doID)
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM delivery_orders WHERE id=$1 AND status='DELIVERED'`, doID))
	returnID := f.createReturn(t, p, f.B, doID)
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM return_delivery_orders WHERE id=$1 AND company_id=$2 AND original_delivery_order_id=$3`, returnID, f.B.ID, doID))

	// Company A builds on the rc11 company.
	soA, _ := f.createSalesOrder(t, p, f.A, o2cLine{ProductID: f.A.ProductID, Qty: 1, UnitPrice: 100})
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM sales_orders WHERE id=$1 AND company_id=$2`, soA, f.A.ID))

	// AR invoice: POSTED for the customer.
	invoiceID := f.createARInvoice(t, f.A, f.A.CustomerID, 1500)
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM ar_invoices WHERE id=$1 AND customer_id=$2 AND status='POSTED' AND total=1500`, invoiceID, f.A.CustomerID))
}
