package wms

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// WaveRow is an open wave with its tasks, and the delivery orders that it can still take.
type WaveRow struct {
	ID, WarehouseID           int64
	Number, Status, Warehouse string
	Done, More                int64 // tasks that are finished, and open ones that are not shown
	Tasks                     []TaskRow
	Changed                   []ChangedOrder   // delivery orders that no longer ask for what the tasks do
	Deliveries                []choices.Option // some that it can still take, the newest first
	Unshipped                 bool             // goods without a delivery order that are packed, so still in stock
}

// ChangedOrder is a delivery order that asks for something else than the tasks of its wave.
type ChangedOrder struct {
	Wave, ID       int64
	Number, Excess string // what was picked beyond it
}

// Ready says that every task of the wave is dealt with.
func (w WaveRow) Ready() bool {
	return w.Done+int64(len(w.Tasks)) > 0 && w.More == 0 && !w.Unshipped && !slices.ContainsFunc(w.Tasks, func(t TaskRow) bool { return t.Status != "PACKED" })
}

// Untouched says that nothing was picked for the wave, so it can still be cancelled.
func (w WaveRow) Untouched() bool {
	return w.More == 0 && w.Done == 0 && !slices.ContainsFunc(w.Tasks, func(t TaskRow) bool { return t.Status != "OPEN" })
}

// TaskRow is what to pick for a wave.
type TaskRow struct {
	ID, WaveID        int64
	SKU, Product, Bin string
	Delivery          *string
	Requested, Picked string
	Left, Status      string
	DeliveryStatus    *string
}

// Key makes a scan count once, however often the form is sent.
func (TaskRow) Key() string { return uuid.NewString() }

// Job is a put-away or a cross-docking plan that is pending.
type Job struct {
	ID                 int64
	SKU, Product       string
	Quantity, From, To string
}

// Machine is what goods are moved with.
type Machine struct {
	ID                 int64
	Name, Kind, Status string
}

// BinRow is a place in a warehouse.
type BinRow struct {
	ID         int64
	Code, Name string
	Warehouse  string
	Capacity   *string
	Barcodes   string
}

// Board is the page of the warehouse.
type Board struct {
	Waves            []WaveRow
	Total            int64 // how many open waves there are, with those that are not shown
	Warehouse        int64 // that the waves are limited to, 0 for all
	PutAway, Plans   []Job
	Machines         []Machine
	Bins             []BinRow
	Warehouses       []choices.Option
	Receipts, Orders []choices.Option
}

func rowsOf[T any](ctx context.Context, h *Handler, query string, args ...any) ([]T, error) {
	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// How much the page shows at once: waves, and open tasks of each.
const (
	shownWaves = 30
	shownTasks = 100
)

func (h *Handler) board(ctx context.Context, companyID, warehouseID int64) (b Board, err error) {
	b.Warehouse = warehouseID
	var errs [7]error
	type wave struct {
		ID, WarehouseID           int64
		Number, Status, Warehouse string
		Done, Open                int64
		Unshipped                 bool
		Total                     int64
	}
	// The newest, so that the one just made is among them; released ones come first on the page.
	waves, err := rowsOf[wave](ctx, h, `SELECT v.id,v.warehouse_id,v.number,v.status,w.name,COALESCE(t.done,0),COALESCE(t.open,0),COALESCE(t.unshipped,FALSE),v.total
		FROM (SELECT *,COUNT(*) OVER () AS total FROM wms_pick_waves WHERE company_id=$1 AND status IN ('DRAFT','RELEASED') AND ($3::bigint=0 OR warehouse_id=$3) ORDER BY id DESC LIMIT $2) v JOIN warehouses w ON w.id=v.warehouse_id
			LEFT JOIN LATERAL (SELECT COUNT(*) FILTER (WHERE x.status IN ('SHIPPED','CANCELLED')) AS done,COUNT(*) FILTER (WHERE x.status NOT IN ('SHIPPED','CANCELLED')) AS open,BOOL_OR(x.status='PACKED' AND x.delivery_order_id IS NULL) AS unshipped FROM wms_pick_tasks x WHERE x.wave_id=v.id) t ON TRUE
		ORDER BY v.status DESC,v.id`, companyID, shownWaves, warehouseID)
	if err != nil {
		return b, err
	}
	ids := make([]int64, len(waves))
	for i, v := range waves {
		ids[i], b.Total = v.ID, v.Total
	}
	// What is finished needs nobody; it is only counted.
	tasks, err := rowsOf[TaskRow](ctx, h, `SELECT id,wave_id,sku,name,bin,delivery,requested,picked,rest,status,delivery_status FROM (
			SELECT t.id,t.wave_id,p.sku,p.name,COALESCE(n.code,'') AS bin,o.doc_number AS delivery,TRIM_SCALE(t.requested_qty)::text AS requested,TRIM_SCALE(t.picked_qty)::text AS picked,TRIM_SCALE(t.requested_qty-t.picked_qty)::text AS rest,t.status,o.status::text AS delivery_status,
				ROW_NUMBER() OVER (PARTITION BY t.wave_id ORDER BY n.code NULLS LAST,p.sku,t.id) AS place
			FROM wms_pick_tasks t JOIN wms_pick_waves v ON v.id=t.wave_id JOIN products p ON p.id=t.product_id LEFT JOIN delivery_orders o ON o.id=t.delivery_order_id
				LEFT JOIN LATERAL (SELECT x.code FROM wms_bins x WHERE x.id=COALESCE(t.source_bin_id,(SELECT MIN(a.bin_id) FROM wms_putaway_tasks a JOIN wms_bins y ON y.id=a.bin_id AND y.warehouse_id=v.warehouse_id AND y.active WHERE a.company_id=t.company_id AND a.product_id=t.product_id AND a.status='COMPLETED'))) n ON TRUE
			WHERE t.wave_id=ANY($1) AND t.company_id=$2 AND t.status NOT IN ('SHIPPED','CANCELLED')) found WHERE place<=$3 ORDER BY wave_id,place`, ids, companyID, shownTasks)
	if err != nil {
		return b, err
	}
	type delivery struct {
		Wave         int64
		ID           int64
		Number, Name string
	}
	deliveries, err := rowsOf[delivery](ctx, h, `SELECT v.id,d.id,d.doc_number,d.name FROM wms_pick_waves v CROSS JOIN LATERAL (SELECT o.id,o.doc_number,c.name FROM delivery_orders o JOIN customers c ON c.id=o.customer_id
			WHERE o.company_id=v.company_id AND o.warehouse_id=v.warehouse_id AND o.status IN ('DRAFT','CONFIRMED') AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks t WHERE t.delivery_order_id=o.id AND t.status<>'CANCELLED') ORDER BY o.id DESC LIMIT 100) d
		WHERE v.id=ANY($1) AND v.company_id=$2`, ids, companyID)
	if err != nil {
		return b, err
	}
	changed, err := rowsOf[ChangedOrder](ctx, h, `SELECT w.wave_id,o.id,o.doc_number,COALESCE(d.excess,'') FROM (SELECT DISTINCT wave_id,delivery_order_id FROM wms_pick_tasks WHERE wave_id=ANY($1) AND company_id=$2 AND delivery_order_id IS NOT NULL AND status NOT IN ('SHIPPED','CANCELLED')) w
			JOIN delivery_orders o ON o.id=w.delivery_order_id AND o.status IN ('DRAFT','CONFIRMED')
			CROSS JOIN LATERAL (SELECT COUNT(*) AS differences,STRING_AGG(TRIM_SCALE(t.picked-COALESCE(l.quantity,0))||' × '||p.sku,', ' ORDER BY p.sku) FILTER (WHERE t.open AND t.picked>COALESCE(l.quantity,0)) AS excess
				FROM (SELECT product_id,SUM(quantity_to_deliver) AS quantity FROM delivery_order_lines WHERE delivery_order_id=o.id GROUP BY 1) l
				FULL JOIN (SELECT product_id,SUM(requested_qty) AS quantity,SUM(picked_qty) AS picked,BOOL_OR(status<>'SHIPPED') AS open FROM wms_pick_tasks WHERE wave_id=w.wave_id AND delivery_order_id=o.id AND status<>'CANCELLED' GROUP BY 1) t USING (product_id) JOIN products p ON p.id=product_id
				-- What somebody did not find is no change of the order.
				WHERE l.quantity IS NULL OR l.quantity NOT IN (t.quantity,t.picked) OR t.quantity IS NULL AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks c WHERE c.wave_id=w.wave_id AND c.delivery_order_id=o.id AND c.product_id=l.product_id AND c.not_found AND c.requested_qty=l.quantity)) d
		WHERE d.differences>0 ORDER BY o.id`, ids, companyID)
	if err != nil {
		return b, err
	}
	for _, v := range waves {
		row := WaveRow{ID: v.ID, WarehouseID: v.WarehouseID, Number: v.Number, Status: v.Status, Warehouse: v.Warehouse, Done: v.Done, More: max(v.Open-shownTasks, 0), Unshipped: v.Unshipped}
		for _, task := range tasks {
			if task.WaveID == v.ID {
				row.Tasks = append(row.Tasks, task)
			}
		}
		for _, d := range deliveries {
			if d.Wave == v.ID {
				row.Deliveries = append(row.Deliveries, choices.Option{ID: d.ID, Code: d.Number, Name: d.Name})
			}
		}
		for _, d := range changed {
			if d.Wave == v.ID {
				row.Changed = append(row.Changed, d)
			}
		}
		b.Waves = append(b.Waves, row)
	}
	b.PutAway, errs[0] = rowsOf[Job](ctx, h, `SELECT t.id,p.sku,p.name,TRIM_SCALE(t.quantity)::text,'',n.code||' · '||w.name FROM wms_putaway_tasks t JOIN products p ON p.id=t.product_id JOIN wms_bins n ON n.id=t.bin_id JOIN warehouses w ON w.id=n.warehouse_id WHERE t.company_id=$1 AND t.status IN ('PENDING','IN_PROGRESS') ORDER BY t.id LIMIT 100`, companyID)
	b.Plans, errs[1] = rowsOf[Job](ctx, h, `SELECT t.id,p.sku,p.name,TRIM_SCALE(t.quantity)::text,COALESCE(g.number,'—'),COALESCE(o.doc_number,'—') FROM wms_cross_docking_plans t JOIN products p ON p.id=t.product_id LEFT JOIN grns g ON g.id=t.source_receipt_id AND g.company_id=t.company_id LEFT JOIN sales_orders o ON o.id=t.target_order_id AND o.company_id=t.company_id WHERE t.company_id=$1 AND t.status='PENDING' ORDER BY t.id LIMIT 100`, companyID)
	b.Machines, errs[2] = rowsOf[Machine](ctx, h, `SELECT id,name,type,status FROM wms_mhe_equipment WHERE company_id=$1 ORDER BY name,id LIMIT 200`, companyID)
	b.Bins, errs[3] = rowsOf[BinRow](ctx, h, `SELECT n.id,n.code,n.name,w.name,TRIM_SCALE(n.capacity)::text,COALESCE((SELECT STRING_AGG(a.barcode,', ' ORDER BY a.barcode) FROM wms_barcode_aliases a WHERE a.bin_id=n.id),'')
		FROM wms_bins n JOIN warehouses w ON w.id=n.warehouse_id WHERE n.company_id=$1 AND n.active ORDER BY w.name,n.code LIMIT 500`, companyID)
	b.Warehouses, errs[4] = choices.NewService(h.pool).Warehouses(ctx, companyID)
	b.Receipts, errs[5] = rowsOf[choices.Option](ctx, h, `SELECT g.id,g.number,s.name FROM grns g JOIN suppliers s ON s.id=g.supplier_id WHERE g.company_id=$1 AND g.status='POSTED' ORDER BY g.id DESC LIMIT 100`, companyID)
	b.Orders, errs[6] = rowsOf[choices.Option](ctx, h, `SELECT o.id,o.doc_number,c.name FROM sales_orders o JOIN customers c ON c.id=o.customer_id WHERE o.company_id=$1 AND o.status IN ('CONFIRMED','PROCESSING') ORDER BY o.id DESC LIMIT 100`, companyID)
	return b, errors.Join(errs[:]...)
}

// operations shows what is to be done in the warehouses of a company.
func (h *Handler) operations(w http.ResponseWriter, r *http.Request) {
	_, company, ok := sessionIDs(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	board, err := h.board(r.Context(), company, number(r.URL.Query().Get("warehouse")))
	if err != nil {
		h.logger.Error("warehouse page", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions of the warehouse page", slog.Any("error", err))
	}
	s := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), s)
	if err := h.templates.Render(w, "pages/wms/operations.html", view.TemplateData{Title: "Operasi gudang / Warehouse operations", CurrentPath: r.URL.Path, CSRFToken: token, Flash: s.PopFlash(),
		Data: map[string]any{"Board": board, "Manages": slices.Contains(granted, shared.PermWMSManage)}}); err != nil {
		h.logger.Error("render warehouse page", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}
