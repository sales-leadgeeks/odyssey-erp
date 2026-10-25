//go:build integration

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
)

// The TestSalesScope suites check the S2 tenant boundary against the real
// SQL: every by-id customer, quotation and sales order read or write carries
// the company, and order/quotation lines only accept products that are shared
// (company_id IS NULL) or owned by the document's company. Like the other o2c
// suites they must not call t.Parallel() and run with -p 1.

// salesScopeDraftOrder creates a DRAFT sales order of company c through the
// sales service with one line of productID.
func salesScopeDraftOrder(t *testing.T, f o2cFixture, c o2cCompany, productID int64) *orders.SalesOrder {
	t.Helper()
	so, err := f.sales.Create(context.Background(), orders.CreateSalesOrderRequest{
		CompanyID: c.ID, CustomerID: c.CustomerID, OrderDate: c.DocDate, Currency: "IDR",
		Lines: []orders.CreateSalesOrderLineReq{{ProductID: productID, FulfillmentWarehouseID: c.WarehouseID, Quantity: 1, UOM: "EA", UnitPrice: 10, LineOrder: 1}},
	}, c.UserID)
	require.NoError(t, err)
	require.Equal(t, orders.SalesOrderStatusDraft, so.Status)
	return so
}

// salesScopeDraftQuotation inserts a DRAFT quotation of company c (a
// prerequisite: quotation numbers are global, so SQL with a unique number
// avoids colliding with another company's sequence).
func salesScopeDraftQuotation(t *testing.T, p *pgxpool.Pool, c o2cCompany) (int64, string) {
	t.Helper()
	var id int64
	doc := fmt.Sprintf("QT-SCOPE-%d-%d", c.ID, time.Now().UnixNano())
	require.NoError(t, p.QueryRow(context.Background(), `INSERT INTO quotations(doc_number,company_id,customer_id,quote_date,valid_until,status,currency,created_by)
		VALUES($1,$2,$3,CURRENT_DATE,CURRENT_DATE+30,'DRAFT','IDR',$4) RETURNING id`, doc, c.ID, c.CustomerID, c.UserID).Scan(&id))
	return id, doc
}

func TestSalesScopeCustomerRepository(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := customers.NewRepository(p)

	got, err := repo.Get(ctx, f.A.ID, f.A.CustomerID)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, got.CompanyID)

	_, err = repo.Get(ctx, f.B.ID, f.A.CustomerID)
	require.ErrorIs(t, err, customers.ErrNotFound, "company B reads company A's customer")

	err = repo.Update(ctx, f.B.ID, f.A.CustomerID, map[string]interface{}{"name": "renamed by B"})
	require.ErrorIs(t, err, customers.ErrNotFound, "company B updates company A's customer")
	var name string
	require.NoError(t, p.QueryRow(ctx, `SELECT name FROM customers WHERE id=$1`, f.A.CustomerID).Scan(&name))
	require.NotEqual(t, "renamed by B", name)
}

func TestSalesScopeQuotationRepository(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := quotations.NewRepository(p)
	id, doc := salesScopeDraftQuotation(t, p, f.A)

	got, err := repo.Get(ctx, f.A.ID, id)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, got.CompanyID)

	_, err = repo.Get(ctx, f.B.ID, id)
	require.ErrorIs(t, err, quotations.ErrNotFound, "Get with the wrong company")
	_, err = repo.GetByDocNumber(ctx, f.B.ID, doc)
	require.ErrorIs(t, err, quotations.ErrNotFound, "GetByDocNumber with the wrong company")

	err = repo.UpdateStatus(ctx, f.B.ID, id, quotations.QuotationStatusSubmitted, f.B.UserID, nil)
	require.ErrorIs(t, err, quotations.ErrNotFound, "UpdateStatus with the wrong company")
	err = repo.Update(ctx, f.B.ID, id, map[string]interface{}{"notes": "changed by B"})
	require.ErrorIs(t, err, quotations.ErrNotFound, "Update with the wrong company")
	var status string
	var notes *string
	require.NoError(t, p.QueryRow(ctx, `SELECT status::text, notes FROM quotations WHERE id=$1`, id).Scan(&status, &notes))
	require.Equal(t, "DRAFT", status, "UpdateStatus with the wrong company must affect 0 rows")
	require.Nil(t, notes, "Update with the wrong company must affect 0 rows")

	require.NoError(t, repo.UpdateStatus(ctx, f.A.ID, id, quotations.QuotationStatusSubmitted, f.A.UserID, nil))
	require.NoError(t, p.QueryRow(ctx, `SELECT status::text FROM quotations WHERE id=$1`, id).Scan(&status))
	require.Equal(t, "SUBMITTED", status)
}

func TestSalesScopeQuotationLineProducts(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := quotations.NewRepository(p)
	id, _ := salesScopeDraftQuotation(t, p, f.A)
	line := func(productID int64) quotations.QuotationLine {
		return quotations.QuotationLine{QuotationID: id, ProductID: productID, Quantity: 1, UOM: "EA", UnitPrice: 10, LineTotal: 10, LineOrder: 1}
	}

	_, err := repo.InsertLine(ctx, line(f.B.ProductID))
	require.ErrorIs(t, err, quotations.ErrProductNotAvailable, "company B's product on company A's quotation")
	_, err = repo.InsertLine(ctx, line(f.SharedProductID))
	require.NoError(t, err, "a shared (NULL-company) product")
	_, err = repo.InsertLine(ctx, line(f.A.ProductID))
	require.NoError(t, err, "company A's own product")

	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM quotation_lines WHERE quotation_id=$1`, id).Scan(&n))
	require.Equal(t, 2, n)
}

func TestSalesScopeOrderRepository(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := orders.NewRepository(p)
	so := salesScopeDraftOrder(t, f, f.A, f.A.ProductID)

	got, err := repo.Get(ctx, f.A.ID, so.ID)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, got.CompanyID)

	_, err = repo.Get(ctx, f.B.ID, so.ID)
	require.ErrorIs(t, err, orders.ErrNotFound, "Get with the wrong company")
	_, err = repo.GetByDocNumber(ctx, f.B.ID, so.DocNumber)
	require.ErrorIs(t, err, orders.ErrNotFound, "GetByDocNumber with the wrong company")

	err = repo.UpdateStatus(ctx, f.B.ID, so.ID, orders.SalesOrderStatusConfirmed, f.B.UserID, nil)
	require.ErrorIs(t, err, orders.ErrNotFound, "UpdateStatus with the wrong company")
	err = repo.Update(ctx, f.B.ID, so.ID, map[string]interface{}{"notes": "changed by B"})
	require.ErrorIs(t, err, orders.ErrNotFound, "Update with the wrong company")
	var status string
	var notes *string
	require.NoError(t, p.QueryRow(ctx, `SELECT status::text, notes FROM sales_orders WHERE id=$1`, so.ID).Scan(&status, &notes))
	require.Equal(t, "DRAFT", status, "UpdateStatus with the wrong company must affect 0 rows")
	require.Nil(t, notes, "Update with the wrong company must affect 0 rows")

	// The service hides the order from company B on every verb.
	_, err = f.sales.Confirm(ctx, f.B.ID, so.ID, f.B.UserID)
	require.ErrorIs(t, err, orders.ErrNotFound)
	_, err = f.sales.Cancel(ctx, f.B.ID, so.ID, f.B.UserID, "not mine")
	require.ErrorIs(t, err, orders.ErrNotFound)
	require.NoError(t, p.QueryRow(ctx, `SELECT status::text FROM sales_orders WHERE id=$1`, so.ID).Scan(&status))
	require.Equal(t, "DRAFT", status)

	_, err = f.sales.Confirm(ctx, f.A.ID, so.ID, f.A.UserID)
	require.NoError(t, err)
	require.NoError(t, p.QueryRow(ctx, `SELECT status::text FROM sales_orders WHERE id=$1`, so.ID).Scan(&status))
	require.Equal(t, "CONFIRMED", status)
}

func TestSalesScopeOrderLineProducts(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := orders.NewRepository(p)
	so := salesScopeDraftOrder(t, f, f.A, f.A.ProductID)
	line := func(productID, warehouseID int64) orders.SalesOrderLine {
		return orders.SalesOrderLine{SalesOrderID: so.ID, ProductID: productID, FulfillmentWarehouseID: &warehouseID, Quantity: 1, UOM: "EA", UnitPrice: 10, LineTotal: 10, LineOrder: 2}
	}

	_, err := repo.InsertLine(ctx, line(f.B.ProductID, f.A.WarehouseID))
	require.ErrorIs(t, err, orders.ErrProductNotAvailable, "company B's product on company A's order")
	_, err = repo.InsertLine(ctx, line(f.A.ProductID, f.B.WarehouseID))
	require.ErrorIs(t, err, orders.ErrWarehouseNotAvailable, "company B's warehouse on company A's order")
	_, err = repo.InsertLine(ctx, line(f.SharedProductID, f.A.WarehouseID))
	require.NoError(t, err, "a shared (NULL-company) product")

	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM sales_order_lines WHERE sales_order_id=$1`, so.ID).Scan(&n))
	require.Equal(t, 2, n)

	// The service rejects company B's warehouse before writing anything.
	var before int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, f.A.ID).Scan(&before))
	_, err = f.sales.Create(ctx, orders.CreateSalesOrderRequest{
		CompanyID: f.A.ID, CustomerID: f.A.CustomerID, OrderDate: f.A.DocDate, Currency: "IDR",
		Lines: []orders.CreateSalesOrderLineReq{{ProductID: f.A.ProductID, FulfillmentWarehouseID: f.B.WarehouseID, Quantity: 1, UOM: "EA", UnitPrice: 10}},
	}, f.A.UserID)
	require.ErrorIs(t, err, orders.ErrWarehouseNotAvailable)
	// And company B's customer.
	_, err = f.sales.Create(ctx, orders.CreateSalesOrderRequest{
		CompanyID: f.A.ID, CustomerID: f.B.CustomerID, OrderDate: f.A.DocDate, Currency: "IDR",
		Lines: []orders.CreateSalesOrderLineReq{{ProductID: f.A.ProductID, FulfillmentWarehouseID: f.A.WarehouseID, Quantity: 1, UOM: "EA", UnitPrice: 10}},
	}, f.A.UserID)
	require.ErrorIs(t, err, customers.ErrNotFound)
	var after int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, f.A.ID).Scan(&after))
	require.Equal(t, before, after)
}
