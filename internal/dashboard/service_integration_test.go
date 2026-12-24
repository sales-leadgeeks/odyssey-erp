//go:build integration

package dashboard

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// TestKPIsAreScopedToOneCompany gives two companies different books and reads
// each one's figures.
func TestKPIsAreScopedToOneCompany(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	suffix := fmt.Sprint(time.Now().UnixNano())
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, pool.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "kpi-"+suffix+"@example.test")
	category := id(`INSERT INTO categories(code,name) VALUES($1,'KPI') RETURNING id`, "KPI-"+suffix)
	unit := id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "K"+suffix)

	// company n gets amounts scaled by n, so a leak changes every figure.
	setup := func(n int) int64 {
		tag := fmt.Sprintf("%d-%s", n, suffix)
		company := id(`INSERT INTO companies(code,name) VALUES($1,'KPI') RETURNING id`, "K"+tag)
		branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'KPI') RETURNING id`, company, "B"+tag)
		warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'KPI') RETURNING id`, branch, "W"+tag)
		customer := id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'KPI customer',$2,$3) RETURNING id`, "C"+tag, company, user)
		supplier := id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'KPI supplier',$2) RETURNING id`, "S"+tag, company)
		product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,min_stock) VALUES($1,'KPI',$2,$3,1,$4,100) RETURNING id`, "P"+tag, category, unit, company)
		exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3,10)`, warehouse, product, n)
		for i := range n {
			exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,expected_delivery_date,status,currency,created_by) VALUES($1,$2,$3,CURRENT_DATE,CURRENT_DATE-1,'CONFIRMED','IDR',$4)`, fmt.Sprintf("SO%d-%s", i, tag), company, customer, user)
			exec(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'APPROVAL',$3)`, fmt.Sprintf("PO%d-%s", i, tag), supplier, company)
		}
		exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,$3,'POSTED',NOW()-INTERVAL '2 days')`, "AR1"+tag, customer, 100*n)
		exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,$3,'POSTED',NOW()+INTERVAL '9 days')`, "AR2"+tag, customer, 10*n)
		// As the application writes them: without a company, one in USD.
		exec(`INSERT INTO ap_invoices(number,supplier_id,total,status,due_at) VALUES($1,$2,$3,'POSTED',CURRENT_DATE+3)`, "AP1"+tag, supplier, 1000*n)
		exec(`INSERT INTO ap_invoices(number,supplier_id,total,status,due_at,currency,fx_rate) VALUES($1,$2,$3,'POSTED',CURRENT_DATE+30,'USD',5)`, "AP2"+tag, supplier, n)
		// Never stocked, and discontinued: only the first is low.
		exec(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,min_stock) VALUES($1,'KPI',$2,$3,1,$4,5)`, "Q"+tag, category, unit, company)
		exec(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,min_stock,is_active) VALUES($1,'KPI',$2,$3,1,$4,5,FALSE)`, "R"+tag, category, unit, company)
		return company
	}

	all := Access{SalesOrders: true, Deliveries: true, Receivables: true, Payables: true, Inventory: true, Purchasing: true, Results: true}
	svc := NewService(pool)
	for _, n := range []int{1, 3} {
		company := setup(n)
		k, err := svc.GetKPIs(ctx, company, all)
		require.NoError(t, err)
		require.Equal(t, n, *k.OpenSalesOrders)
		require.Equal(t, n, *k.OverdueSO)
		require.Equal(t, 0, *k.SOPendingApproval)
		require.Len(t, k.RecentOrders, n)
		require.Equal(t, "KPI customer", k.RecentOrders[0].Customer)
		require.Equal(t, 0, *k.PendingDeliveries)
		require.InDelta(t, 110*n, *k.AROutstanding, 0.001)
		require.InDelta(t, 100*n, *k.AROverdue, 0.001)
		require.InDelta(t, 10*n, *k.ARCurrent, 0.001)
		require.InDelta(t, 1005*n, *k.APOutstanding, 0.001)
		require.InDelta(t, 1000*n, *k.APDueThisWeek, 0.001)
		require.Equal(t, 2, *k.InvoicesPending)
		require.Equal(t, 2, *k.LowStockItems)
		require.InDelta(t, 10*n, *k.TotalInventoryValue, 0.001)
		require.Equal(t, n, *k.POPendingApproval)
		require.Zero(t, *k.RevenueThisMonth)

		none, err := svc.GetKPIs(ctx, company, Access{})
		require.NoError(t, err)
		require.Equal(t, &KPIData{}, none)
	}

	exec(`INSERT INTO audit_logs(actor_id,action,entity,entity_id) VALUES($1,'post','kpi','1')`, user)
	mine, err := svc.GetRecentActivity(ctx, user, 10)
	require.NoError(t, err)
	require.Len(t, mine, 1)
	require.Equal(t, "kpi", mine[0].Entity)
	others, err := svc.GetRecentActivity(ctx, id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "kpi2-"+suffix+"@example.test"), 10)
	require.NoError(t, err)
	require.Empty(t, others)
}
