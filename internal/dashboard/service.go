package dashboard

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Access says which figures the caller may see. Each one follows the view
// permission of the module the figure comes from.
type Access struct {
	SalesOrders bool
	Deliveries  bool
	Receivables bool
	Payables    bool
	Inventory   bool
	Purchasing  bool
	Results     bool
}

// KPIData holds the dashboard figures of one company. A figure the caller may
// not see is absent from the JSON, which is different from a figure of zero.
type KPIData struct {
	OpenSalesOrders   *int          `json:"open_sales_orders,omitempty"`
	OverdueSO         *int          `json:"overdue_so,omitempty"`
	SOPendingApproval *int          `json:"so_pending_approval,omitempty"`
	RecentOrders      []RecentOrder `json:"recent_orders,omitempty"`

	PendingDeliveries *int `json:"pending_deliveries,omitempty"`

	AROutstanding *float64 `json:"ar_outstanding,omitempty"`
	AROverdue     *float64 `json:"ar_overdue,omitempty"`
	ARCurrent     *float64 `json:"ar_current,omitempty"`

	APOutstanding   *float64 `json:"ap_outstanding,omitempty"`
	APDueThisWeek   *float64 `json:"ap_due_this_week,omitempty"`
	InvoicesPending *int     `json:"invoices_pending,omitempty"`

	LowStockItems       *int     `json:"low_stock_items,omitempty"`
	TotalInventoryValue *float64 `json:"total_inventory_value,omitempty"`

	POPendingApproval *int `json:"po_pending_approval,omitempty"`

	RevenueThisMonth *float64 `json:"revenue_this_month,omitempty"`
	NetProfitMTD     *float64 `json:"net_profit_mtd,omitempty"`
}

// RecentOrder is one row of the latest sales orders.
type RecentOrder struct {
	ID       int64   `json:"id"`
	Number   string  `json:"number"`
	Customer string  `json:"customer"`
	Status   string  `json:"status"`
	Currency string  `json:"currency"`
	Total    float64 `json:"total"`
}

// RecentActivity represents a single activity entry.
type RecentActivity struct {
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
	Entity   string    `json:"entity"`
	EntityID string    `json:"entity_id"`
}

// Service provides dashboard data.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a dashboard service.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// GetKPIs reads the figures of one company that access allows. Any failing
// query fails the call: a dashboard that shows zero for "unknown" is worse
// than one that says it could not load.
func (s *Service) GetKPIs(ctx context.Context, companyID int64, access Access) (*KPIData, error) {
	kpi := &KPIData{}
	read := func(name, query string, dest ...any) error {
		if err := s.pool.QueryRow(ctx, query, companyID).Scan(dest...); err != nil {
			return fmt.Errorf("dashboard: %s: %w", name, err)
		}
		return nil
	}
	if access.SalesOrders {
		if err := read("sales orders", `
			SELECT COUNT(*) FILTER (WHERE status IN ('DRAFT', 'CONFIRMED', 'PROCESSING')),
			       COUNT(*) FILTER (WHERE status IN ('CONFIRMED', 'PROCESSING') AND expected_delivery_date < CURRENT_DATE),
			       COUNT(*) FILTER (WHERE status = 'DRAFT')
			FROM sales_orders WHERE company_id = $1`,
			&kpi.OpenSalesOrders, &kpi.OverdueSO, &kpi.SOPendingApproval); err != nil {
			return nil, err
		}
		orders, err := s.recentOrders(ctx, companyID)
		if err != nil {
			return nil, err
		}
		kpi.RecentOrders = orders
	}
	if access.Deliveries {
		if err := read("deliveries", `
			SELECT COUNT(*) FROM delivery_orders WHERE status IN ('DRAFT', 'CONFIRMED') AND company_id = $1`,
			&kpi.PendingDeliveries); err != nil {
			return nil, err
		}
	}
	if access.Receivables {
		// An AR invoice belongs to the company of its customer. Balances are in
		// the invoice currency; the rate locked on it gives the company's own.
		if err := read("receivables", `
			SELECT COALESCE(SUM(b.balance * COALESCE(i.fx_rate, 1)), 0),
			       COALESCE(SUM(b.balance * COALESCE(i.fx_rate, 1)) FILTER (WHERE b.due_at < CURRENT_DATE), 0),
			       COALESCE(SUM(b.balance * COALESCE(i.fx_rate, 1)) FILTER (WHERE b.due_at >= CURRENT_DATE), 0)
			FROM v_ar_invoice_balance b JOIN ar_invoices i ON i.id = b.id JOIN customers c ON c.id = b.customer_id
			WHERE c.company_id = $1 AND b.status = 'POSTED'`,
			&kpi.AROutstanding, &kpi.AROverdue, &kpi.ARCurrent); err != nil {
			return nil, err
		}
	}
	if access.Payables {
		// ap_invoices.company_id is only set on some paths, so the supplier
		// decides where it is not.
		if err := read("payables", `
			SELECT COALESCE(SUM(b.balance * COALESCE(i.fx_rate, 1)), 0),
			       COALESCE(SUM(b.balance * COALESCE(i.fx_rate, 1)) FILTER (WHERE b.due_at <= CURRENT_DATE + 7), 0),
			       COUNT(*) FILTER (WHERE b.balance > 0)
			FROM v_ap_invoice_balance b JOIN ap_invoices i ON i.id = b.id JOIN suppliers s ON s.id = i.supplier_id
			WHERE COALESCE(i.company_id, s.company_id) = $1 AND b.status = 'POSTED'`,
			&kpi.APOutstanding, &kpi.APDueThisWeek, &kpi.InvoicesPending); err != nil {
			return nil, err
		}
	}
	if access.Inventory {
		if err := read("low stock", `
			WITH stock AS (
				SELECT ib.product_id, SUM(ib.qty) AS qty
				FROM inventory_balances ib
				JOIN warehouses w ON w.id = ib.warehouse_id
				JOIN branches b ON b.id = w.branch_id
				WHERE b.company_id = $1
				GROUP BY ib.product_id),
			moving AS (SELECT product_id, SUM(qty) AS qty FROM v_goods_in_transit WHERE company_id = $1 GROUP BY product_id)
			SELECT COUNT(*)
			FROM products p LEFT JOIN stock s ON s.product_id = p.id LEFT JOIN moving m ON m.product_id = p.id
			WHERE p.is_active AND p.deleted_at IS NULL AND p.min_stock > 0
			  AND COALESCE(s.qty, 0) + COALESCE(m.qty, 0) < p.min_stock
			  -- A shared product concerns a company once it stocks it.
			  AND (p.company_id = $1 OR (p.company_id IS NULL AND s.product_id IS NOT NULL))`,
			&kpi.LowStockItems); err != nil {
			return nil, err
		}
		if err := read("inventory value", `
			SELECT COALESCE(SUM(ib.qty * ib.avg_cost), 0) + COALESCE((SELECT SUM(value) FROM v_goods_in_transit WHERE company_id = $1), 0)
			FROM inventory_balances ib
			JOIN warehouses w ON w.id = ib.warehouse_id
			JOIN branches b ON b.id = w.branch_id
			WHERE b.company_id = $1`,
			&kpi.TotalInventoryValue); err != nil {
			return nil, err
		}
	}
	if access.Purchasing {
		if err := read("purchase orders", `SELECT COUNT(*) FROM pos WHERE status = 'APPROVAL' AND company_id = $1`, &kpi.POPendingApproval); err != nil {
			return nil, err
		}
	}
	if access.Results {
		if err := read("results", `
			SELECT COALESCE(SUM(revenue), 0), COALESCE(SUM(net), 0)
			FROM monthly_results WHERE period = TO_CHAR(CURRENT_DATE, 'YYYY-MM') AND company_id = $1`,
			&kpi.RevenueThisMonth, &kpi.NetProfitMTD); err != nil {
			return nil, err
		}
	}
	return kpi, nil
}

func (s *Service) recentOrders(ctx context.Context, companyID int64) ([]RecentOrder, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT o.id, o.doc_number, c.name, o.status::text, o.currency, o.total_amount::float8
		FROM sales_orders o JOIN customers c ON c.id = o.customer_id
		WHERE o.company_id = $1
		ORDER BY o.order_date DESC, o.id DESC LIMIT 5`, companyID)
	if err != nil {
		return nil, fmt.Errorf("dashboard: recent orders: %w", err)
	}
	orders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RecentOrder])
	if err != nil {
		return nil, fmt.Errorf("dashboard: recent orders: %w", err)
	}
	return orders, nil
}

// GetRecentActivity returns the user's own latest audited actions. Audit
// records name no company, so anyone else's would leak across tenants; the
// audit timeline has its own permission.
func (s *Service) GetRecentActivity(ctx context.Context, userID int64, limit int) ([]RecentActivity, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT occurred_at, action, entity, entity_id
		FROM audit_logs WHERE actor_id = $1
		ORDER BY occurred_at DESC, id DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("dashboard: activity: %w", err)
	}
	activities, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RecentActivity])
	if err != nil {
		return nil, fmt.Errorf("dashboard: activity: %w", err)
	}
	return activities, nil
}
