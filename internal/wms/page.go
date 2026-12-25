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
	Tasks                     []TaskRow
	Deliveries                []choices.Option
}

// Ready says that every task of the wave is dealt with.
func (w WaveRow) Ready() bool {
	return len(w.Tasks) > 0 && !slices.ContainsFunc(w.Tasks, func(t TaskRow) bool {
		return t.Status != "PACKED" && t.Status != "SHIPPED" && t.Status != "CANCELLED"
	})
}

// TaskRow is what to pick for a wave.
type TaskRow struct {
	ID, WaveID        int64
	SKU, Product, Bin string
	Delivery          *string
	Requested, Picked string
	Left, Status      string
	DeliveryOpen      bool // the delivery order is not confirmed, so nothing is shipped yet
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

func (h *Handler) board(ctx context.Context, companyID int64) (b Board, err error) {
	var errs [7]error
	type wave struct {
		ID, WarehouseID           int64
		Number, Status, Warehouse string
	}
	waves, err := rowsOf[wave](ctx, h, `SELECT v.id,v.warehouse_id,v.number,v.status,w.name FROM wms_pick_waves v JOIN warehouses w ON w.id=v.warehouse_id WHERE v.company_id=$1 AND v.status IN ('DRAFT','RELEASED') ORDER BY v.status DESC,v.id LIMIT 50`, companyID)
	if err != nil {
		return b, err
	}
	tasks, err := rowsOf[TaskRow](ctx, h, `SELECT t.id,t.wave_id,p.sku,p.name,COALESCE(n.code,''),o.doc_number,TRIM_SCALE(t.requested_qty)::text,TRIM_SCALE(t.picked_qty)::text,TRIM_SCALE(t.requested_qty-t.picked_qty)::text,t.status,COALESCE(o.status IN ('DRAFT','CANCELLED'),FALSE)
		FROM wms_pick_tasks t JOIN wms_pick_waves v ON v.id=t.wave_id AND v.status IN ('DRAFT','RELEASED') JOIN products p ON p.id=t.product_id
			LEFT JOIN wms_bins n ON n.id=COALESCE(t.source_bin_id,(SELECT MIN(a.bin_id) FROM wms_putaway_tasks a JOIN wms_bins x ON x.id=a.bin_id AND x.warehouse_id=v.warehouse_id AND x.active WHERE a.company_id=t.company_id AND a.product_id=t.product_id AND a.status='COMPLETED'))
			LEFT JOIN delivery_orders o ON o.id=t.delivery_order_id
		WHERE t.company_id=$1 ORDER BY n.code NULLS LAST,p.sku,t.id LIMIT 1000`, companyID)
	if err != nil {
		return b, err
	}
	type delivery struct {
		ID, WarehouseID int64
		Number, Name    string
	}
	deliveries, err := rowsOf[delivery](ctx, h, `SELECT o.id,o.warehouse_id,o.doc_number,c.name FROM delivery_orders o JOIN customers c ON c.id=o.customer_id
		WHERE o.company_id=$1 AND o.status IN ('DRAFT','CONFIRMED') AND NOT EXISTS (SELECT 1 FROM wms_pick_tasks t WHERE t.delivery_order_id=o.id AND t.status<>'CANCELLED') ORDER BY o.delivery_date,o.id LIMIT 200`, companyID)
	if err != nil {
		return b, err
	}
	for _, v := range waves {
		row := WaveRow{ID: v.ID, WarehouseID: v.WarehouseID, Number: v.Number, Status: v.Status, Warehouse: v.Warehouse}
		for _, task := range tasks {
			if task.WaveID == v.ID {
				row.Tasks = append(row.Tasks, task)
			}
		}
		for _, d := range deliveries {
			if d.WarehouseID == v.WarehouseID {
				row.Deliveries = append(row.Deliveries, choices.Option{ID: d.ID, Code: d.Number, Name: d.Name})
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
	board, err := h.board(r.Context(), company)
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
