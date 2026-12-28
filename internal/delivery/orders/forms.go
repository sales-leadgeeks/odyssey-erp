package orders

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Forms reads what the pages offer to choose from.
type Forms struct{ pool *pgxpool.Pool }

// NewForms returns the choices of the delivery pages.
func NewForms(pool *pgxpool.Pool) *Forms { return &Forms{pool: pool} }

// OrderToDeliver is a sales order with goods that no delivery order has taken yet.
type OrderToDeliver struct {
	ID               int64
	Number, Customer string
	Date             time.Time
	Status           string
	Lines            int // with something left
}

// Deliverable reports whether goods of the order may leave.
func (o OrderToDeliver) Deliverable() bool {
	return o.Status == "CONFIRMED" || o.Status == "PROCESSING"
}

// LineToDeliver is a line of a sales order. Quantities are exact text; Remaining is what
// a delivery may still take: ordered, less delivered, less reserved by others.
type LineToDeliver struct {
	SalesOrderLineID, ProductID             int64
	SKU, Name, UOM                          string
	Ordered, Delivered, Reserved, Remaining string
	Left                                    bool // something remains
	WarehouseID                             *int64
	Warehouse                               string
	Quantity, Notes                         string // as entered
	// Of what was ordered in a further unit: that unit, and the quantity in it.
	UnitID  int64
	In      string
	Num     int64
	Den     int64
	Written string
	Units   []units.Unit `db:"-"` // to choose from
	Unit    string       `db:"-"` // that was chosen
}

// Base says whether it was ordered in the base unit.
func (l LineToDeliver) Base() bool { return l.UnitID == 0 }

// propose is everything that is left, in the unit of the order if it comes out in that.
func (l *LineToDeliver) propose() {
	l.Quantity = l.Remaining
	left, err := shared.ParseAmount(l.Remaining)
	if l.Base() || err != nil {
		return
	}
	if of, ok := (units.Unit{ID: l.UnitID, Name: l.In, Num: l.Num, Den: l.Den}).FromBase(left); ok {
		l.Quantity, l.Unit = strconv.FormatFloat(of, 'f', -1, 64), l.In
	}
}

// lineLeft joins what other open delivery orders reserve, as OpenDeliveryQuantities
// counts it. $3 is the delivery order that is being changed, or 0.
const lineLeft = ` CROSS JOIN LATERAL (SELECT COALESCE(SUM(dl.quantity_to_deliver),0) AS quantity FROM delivery_order_lines dl JOIN delivery_orders d ON d.id=dl.delivery_order_id
	WHERE dl.sales_order_line_id=l.id AND d.id<>$3 AND d.status IN ('DRAFT','CONFIRMED','IN_TRANSIT')) open `

const orderColumns = `o.id,o.doc_number,c.name,o.order_date::timestamptz,o.status::text`

const mostOrders = 100

// Orders lists confirmed sales orders with goods left to deliver, oldest first, and
// whether there are more.
func (f *Forms) Orders(ctx context.Context, companyID int64, search string) ([]OrderToDeliver, bool, error) {
	rows, err := f.pool.Query(ctx, `SELECT `+orderColumns+`,COUNT(*)::int FROM sales_orders o JOIN customers c ON c.id=o.customer_id JOIN sales_order_lines l ON l.sales_order_id=o.id`+lineLeft+`
		WHERE o.company_id=$1 AND o.status::text IN ('CONFIRMED','PROCESSING') AND l.quantity-l.quantity_delivered-open.quantity>0
		AND ($2='' OR POSITION(LOWER($2) IN LOWER(o.doc_number||' '||c.name))>0)
		GROUP BY o.id,c.name ORDER BY o.order_date,o.id LIMIT $4`, companyID, strings.TrimSpace(search), int64(0), mostOrders+1)
	if err != nil {
		return nil, false, err
	}
	orders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OrderToDeliver])
	return orders[:min(len(orders), mostOrders)], len(orders) > mostOrders, err
}

// Lines returns a sales order of the company and its lines. except is a delivery order
// whose own quantities do not count as reserved.
func (f *Forms) Lines(ctx context.Context, companyID, salesOrderID, except int64) (OrderToDeliver, []LineToDeliver, error) {
	var order OrderToDeliver
	err := f.pool.QueryRow(ctx, `SELECT `+orderColumns+` FROM sales_orders o JOIN customers c ON c.id=o.customer_id WHERE o.company_id=$1 AND o.id=$2`, companyID, salesOrderID).
		Scan(&order.ID, &order.Number, &order.Customer, &order.Date, &order.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return order, nil, ErrNotFound
	}
	if err != nil {
		return order, nil, err
	}
	rows, err := f.pool.Query(ctx, `SELECT l.id,l.product_id,p.sku,p.name,l.uom,TRIM_SCALE(l.quantity)::text,TRIM_SCALE(l.quantity_delivered)::text,TRIM_SCALE(open.quantity)::text,
			TRIM_SCALE(GREATEST(l.quantity-l.quantity_delivered-open.quantity,0))::text,l.quantity-l.quantity_delivered-open.quantity>0,l.fulfillment_warehouse_id,COALESCE(w.name,''),'','',COALESCE(l.written_unit_id,0),COALESCE(l.written_unit,''),COALESCE(l.written_num,1),COALESCE(l.written_den,1),COALESCE(TRIM_SCALE(l.written_qty)::text,'')
		FROM sales_order_lines l JOIN sales_orders o ON o.id=l.sales_order_id JOIN products p ON p.id=l.product_id LEFT JOIN warehouses w ON w.id=l.fulfillment_warehouse_id`+lineLeft+`
		WHERE o.company_id=$1 AND o.id=$2 ORDER BY l.line_order,l.id`, companyID, salesOrderID, except)
	if err != nil {
		return order, nil, err
	}
	lines, err := pgx.CollectRows(rows, pgx.RowToStructByPos[LineToDeliver])
	if err != nil {
		return order, nil, err
	}
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.SalesOrderLineID
		if line.Left {
			order.Lines++
		}
	}
	of, err := f.Units(ctx, companyID, ids)
	for i := range lines {
		lines[i].Units = of[lines[i].ProductID].Further
	}
	return order, lines, err
}

// Warehouse can be chosen in a form.
type Warehouse struct {
	ID   int64
	Name string
}

// Warehouses lists the warehouses of the company.
func (f *Forms) Warehouses(ctx context.Context, companyID int64) ([]Warehouse, error) {
	rows, err := f.pool.Query(ctx, `SELECT w.id,w.name FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1 ORDER BY w.name,w.id`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Warehouse])
}

// warehousesOf are the warehouses that still have to deliver something.
func warehousesOf(lines []LineToDeliver) []Warehouse {
	var found []Warehouse
	seen := map[int64]bool{}
	for _, line := range lines {
		if line.WarehouseID != nil && line.Left && !seen[*line.WarehouseID] {
			seen[*line.WarehouseID] = true
			found = append(found, Warehouse{ID: *line.WarehouseID, Name: line.Warehouse})
		}
	}
	return found
}

// Transport is what carries a delivery: a load, a trip, or a load on a trip. Numbers are empty when there is none.
type Transport struct {
	LoadID int64
	Load   string
	TripID int64
	Trip   string
}

// Transport finds it.
func (f *Forms) Transport(ctx context.Context, companyID, orderID int64) (on Transport, err error) {
	err = f.pool.QueryRow(ctx, `SELECT COALESCE(l.id,0),COALESCE(l.load_number,''),COALESCE(t.id,0),COALESCE(t.trip_number,'') FROM delivery_orders o
		LEFT JOIN LATERAL (SELECT l.id,l.load_number FROM load_documents d JOIN loads l ON l.id=d.load_id WHERE d.delivery_order_id=o.id AND d.active) l ON TRUE
		LEFT JOIN LATERAL (SELECT t.id,t.trip_number FROM trip_stops p JOIN trips t ON t.id=p.trip_id WHERE (p.delivery_order_id=o.id OR p.load_id=l.id) AND t.status<>'CANCELLED' ORDER BY t.id DESC LIMIT 1) t ON TRUE
		WHERE o.company_id=$1 AND o.id=$2`, companyID, orderID).Scan(&on.LoadID, &on.Load, &on.TripID, &on.Trip)
	return on, err
}
