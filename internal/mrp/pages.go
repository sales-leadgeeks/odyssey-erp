package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/overview"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"

	"github.com/go-chi/chi/v5"
)

func rowsOf[T any](ctx context.Context, h *Handler, query string, args ...any) ([]T, error) {
	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// can says what the user may do on these pages.
type can struct{ Manage, Plan, Produce bool }

func (h *Handler) can(r *http.Request) can {
	manage := h.hasPermission(r, permManage)
	return can{Manage: manage, Plan: manage || h.hasPermission(r, permPlanner), Produce: manage || h.hasPermission(r, permOperator)}
}

// page renders what load returns.
func (h *Handler) page(w http.ResponseWriter, r *http.Request, template, title string, load func(ctx context.Context, company int64) (map[string]any, error)) {
	_, company, ok := ids(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return
	}
	if h.templates == nil || h.pool == nil {
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, "")
		return
	}
	data, err := load(r.Context(), company)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "mrp page", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	data["Can"], data["Today"] = h.can(r), shared.BusinessToday()
	if err := h.templates.Render(w, template, view.TemplateData{Title: title, CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		slog.ErrorContext(r.Context(), "render mrp page", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

// orderRow is a production order in a list.
type orderRow struct {
	ID                              int64
	Number, SKU, Product, Warehouse string
	Planned, Completed, Unit        string
	Start, Due                      *time.Time
	Status                          string
	Late, Held                      bool
	Step                            string // that is next
	Total                           int64
}

const listedOrders = 100

func (h *Handler) ordersPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/orders.html", "Produksi / Production", func(ctx context.Context, company int64) (map[string]any, error) {
		q := r.URL.Query()
		status := strings.ToUpper(strings.TrimSpace(q.Get("status")))
		if !slices.Contains([]string{"DRAFT", "RELEASED", "IN_PROGRESS", "COMPLETED", "CLOSED", "CANCELLED"}, status) {
			status = ""
		}
		search, page := strings.TrimSpace(q.Get("q")), max(int(number(q.Get("page"))), 1)
		orders, err := rowsOf[orderRow](ctx, h, `SELECT o.id,o.number,p.sku,p.name,COALESCE(w.name,''),TRIM_SCALE(o.planned_qty)::text,TRIM_SCALE(o.completed_qty)::text,COALESCE(u.code,''),o.planned_start_date,o.planned_due_date,o.status,
				o.status IN ('DRAFT','RELEASED','IN_PROGRESS') AND COALESCE(o.planned_due_date<$5,FALSE),EXISTS (SELECT 1 FROM qms_holds x WHERE x.company_id=o.company_id AND x.reference_module='WORK_ORDER' AND x.reference_id=o.id AND x.status='ACTIVE'),
				COALESCE((SELECT s.name||' · '||c.name FROM mrp_work_order_operations s JOIN mrp_work_centers c ON c.id=s.work_center_id WHERE s.work_order_id=o.id AND s.status IN ('READY','IN_PROGRESS') AND o.status IN ('RELEASED','IN_PROGRESS') ORDER BY s.sequence LIMIT 1),''),COUNT(*) OVER ()
			FROM mrp_work_orders o JOIN products p ON p.id=o.product_id LEFT JOIN units u ON u.id=p.unit_id LEFT JOIN warehouses w ON w.id=o.warehouse_id
			WHERE o.company_id=$1 AND CASE WHEN $2<>'' THEN o.status=$2 WHEN $3<>'' THEN TRUE ELSE o.status IN ('DRAFT','RELEASED','IN_PROGRESS') OR o.status='COMPLETED' AND o.updated_at>NOW()-INTERVAL '7 days' END
				AND ($3='' OR o.number ILIKE '%'||$3||'%' OR p.sku ILIKE '%'||$3||'%' OR p.name ILIKE '%'||$3||'%')
			ORDER BY o.status IN ('DRAFT','RELEASED','IN_PROGRESS') DESC,o.planned_due_date NULLS LAST,o.id DESC LIMIT $4 OFFSET $6`, company, status, search, listedOrders, shared.BusinessToday(), (page-1)*listedOrders)
		if err != nil {
			return nil, err
		}
		type job struct {
			OrderID                             int64
			Order, SKU, Step, Workplace, Status string
			Minutes                             float64
			Start                               *time.Time
		}
		work, err := rowsOf[job](ctx, h, `SELECT o.id,o.number,p.sku,s.name,c.name,s.status,GREATEST(s.planned_setup_minutes+s.planned_run_minutes-s.actual_setup_minutes-s.actual_run_minutes,0)::float8,s.scheduled_start_at
			FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id=s.work_order_id AND o.status IN ('RELEASED','IN_PROGRESS') JOIN products p ON p.id=o.product_id JOIN mrp_work_centers c ON c.id=s.work_center_id
			WHERE s.company_id=$1 AND s.status IN ('READY','IN_PROGRESS') ORDER BY c.name,s.scheduled_start_at NULLS LAST,o.planned_due_date NULLS LAST,s.id LIMIT 200`, company)
		if err != nil {
			return nil, err
		}
		makeable, err := rowsOf[choices.Option](ctx, h, `SELECT DISTINCT ON (p.sku,p.id) p.id,p.sku,p.name FROM mrp_boms b JOIN products p ON p.id=b.product_id WHERE b.company_id=$1 AND b.active AND b.revision_status='APPROVED' AND (b.effective_to IS NULL OR b.effective_to>=$2) AND p.is_active ORDER BY p.sku,p.id LIMIT 2000`, company, shared.BusinessToday())
		if err != nil {
			return nil, err
		}
		warehouses, err := choices.NewService(h.pool).Warehouses(ctx, company)
		total := int64(0)
		if len(orders) > 0 {
			total = orders[0].Total
		}
		return map[string]any{"Orders": orders, "Work": work, "Products": makeable, "Warehouses": warehouses, "Status": status, "Search": search, "Page": page, "More": int64(page*listedOrders) < total}, err
	})
}

type orderMaterial struct {
	ProductID                                        int64
	SKU, Name, Unit                                  string
	Needed, Issued, Used, Left, Propose, InWarehouse string
	Batch                                            bool
	HasLeft, Short                                   bool
}

type orderStep struct {
	ID                            int64
	Sequence                      int
	Code, Name, Workplace, Status string
	PlannedMinutes, DoneMinutes   float64
	Good, Scrap                   string
	Start, End                    *time.Time
	Waits, Seen                   string
	Behind                        bool // more goods were received than this step has reported
}

func (h *Handler) orderPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/order.html", "Perintah produksi / Production order", func(ctx context.Context, company int64) (map[string]any, error) {
		id := number(chi.URLParam(r, "id"))
		today := shared.BusinessToday()
		type head struct {
			ID                                            int64
			Number, SKU, Product, Unit, Warehouse, Status string
			ProductID                                     int64
			Planned, Completed, Left                      string
			Start, Due                                    *time.Time
			Recipe, Routing                               string
			Batch                                         bool
			CreatedBy                                     int64
			NextRecipe                                    string // that a draft gets when it is released
			HasRouting, HasWIP                            bool
			Holds                                         string
			Stopped                                       bool // for more than an inspection that nobody has made yet
		}
		// A draft takes the recipe and the steps that are in force on the day on which it starts.
		found, err := rowsOf[head](ctx, h, `SELECT o.id,o.number,p.sku,p.name,COALESCE(u.code,''),COALESCE(w.name,''),o.status,o.product_id,TRIM_SCALE(o.planned_qty)::text,TRIM_SCALE(o.completed_qty)::text,TRIM_SCALE(o.planned_qty-o.completed_qty)::text,
				o.planned_start_date,o.planned_due_date,COALESCE(b.version,''),COALESCE(t.code||' '||t.version,''),p.track_batch,o.created_by,
				COALESCE((SELECT n.version FROM mrp_boms n WHERE n.company_id=o.company_id AND n.product_id=o.product_id AND n.active AND n.revision_status='APPROVED' AND n.effective_from<=GREATEST(o.planned_start_date,$3) AND (n.effective_to IS NULL OR n.effective_to>=GREATEST(o.planned_start_date,$3)) ORDER BY n.effective_from DESC,n.id DESC LIMIT 1),''),
				EXISTS (SELECT 1 FROM mrp_routings n WHERE n.company_id=o.company_id AND n.product_id=o.product_id AND n.active),
				EXISTS (SELECT 1 FROM mrp_wip_locations l WHERE l.company_id=o.company_id AND l.warehouse_id=o.warehouse_id AND l.active AND (l.work_center_id IS NULL OR l.work_center_id=(SELECT s.work_center_id FROM mrp_work_order_operations s WHERE s.work_order_id=o.id ORDER BY s.sequence LIMIT 1))),
				COALESCE((SELECT STRING_AGG(x.reason,'; ' ORDER BY x.id) FROM qms_holds x WHERE x.company_id=o.company_id AND x.reference_module='WORK_ORDER' AND x.reference_id=o.id AND x.status='ACTIVE'),''),
				EXISTS (SELECT 1 FROM qms_holds x LEFT JOIN qms_inspections i ON i.hold_id=x.id AND i.company_id=x.company_id WHERE x.company_id=o.company_id AND x.reference_module='WORK_ORDER' AND x.reference_id=o.id AND x.status='ACTIVE' AND COALESCE(i.status NOT IN ('PLANNED','IN_PROGRESS'),TRUE))
			FROM mrp_work_orders o JOIN products p ON p.id=o.product_id LEFT JOIN units u ON u.id=p.unit_id LEFT JOIN warehouses w ON w.id=o.warehouse_id LEFT JOIN mrp_boms b ON b.id=o.bom_id LEFT JOIN mrp_routings t ON t.id=o.routing_id
			WHERE o.id=$1 AND o.company_id=$2`, id, company, today)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, ErrNotFound
		}
		order := found[0]
		materials, err := rowsOf[orderMaterial](ctx, h, `WITH m AS (SELECT product_id,SUM(CASE WHEN movement_type='ISSUE' THEN quantity ELSE -quantity END) AS net FROM mrp_material_movements WHERE work_order_id=$1 AND company_id=$2 GROUP BY 1),
				used AS (SELECT c.component_product_id AS product_id,SUM(ROUND(c.quantity,4)) AS quantity FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1 AND e.company_id=$2 GROUP BY 1),
				needs AS (SELECT l.component_product_id AS product_id,ROUND(o.planned_qty*l.quantity*(1+b.scrap_pct/100)*(1+l.scrap_pct/100),4) AS quantity,l.id FROM mrp_work_orders o JOIN mrp_boms b ON b.id=o.bom_id JOIN mrp_bom_lines l ON l.bom_id=b.id WHERE o.id=$1 AND o.company_id=$2)
			SELECT p.id,p.sku,p.name,COALESCE(u.code,''),TRIM_SCALE(COALESCE(n.quantity,0))::text,TRIM_SCALE(COALESCE(m.net,0))::text,TRIM_SCALE(COALESCE(x.quantity,0))::text,TRIM_SCALE(COALESCE(m.net,0)-COALESCE(x.quantity,0))::text,TRIM_SCALE(GREATEST(LEAST(COALESCE(n.quantity,0)-COALESCE(m.net,0),COALESCE(s.qty,0)),0))::text,
				TRIM_SCALE(COALESCE(s.qty,0))::text,p.track_batch,COALESCE(m.net,0)>COALESCE(x.quantity,0),COALESCE(s.qty,0)<COALESCE(n.quantity,0)-COALESCE(m.net,0)
			FROM (SELECT product_id FROM needs UNION SELECT product_id FROM m) a JOIN products p ON p.id=a.product_id LEFT JOIN units u ON u.id=p.unit_id LEFT JOIN needs n ON n.product_id=p.id LEFT JOIN m ON m.product_id=p.id LEFT JOIN used x ON x.product_id=p.id
				LEFT JOIN mrp_work_orders o ON o.id=$1 AND o.company_id=$2 LEFT JOIN inventory_balances s ON s.warehouse_id=o.warehouse_id AND s.product_id=p.id ORDER BY n.id NULLS LAST,p.sku`, id, company)
		if err != nil {
			return nil, err
		}
		steps, err := rowsOf[orderStep](ctx, h, `SELECT s.id,s.sequence,s.code,s.name,c.name,s.status,(s.planned_setup_minutes+s.planned_run_minutes)::float8,(s.actual_setup_minutes+s.actual_run_minutes)::float8,TRIM_SCALE(s.good_quantity)::text,TRIM_SCALE(s.scrap_quantity)::text,s.scheduled_start_at,s.scheduled_end_at,
				COALESCE((SELECT STRING_AGG(b.name,', ' ORDER BY b.sequence) FROM mrp_operation_dependencies d JOIN mrp_work_order_operations b ON b.id=d.predecessor_operation_id AND b.status<>'COMPLETED' WHERE d.operation_id=s.id),''),`+reportedSoFar+`,
				(SELECT SUM(x.good_quantity) FROM mrp_work_order_operations x WHERE x.work_order_id=s.work_order_id AND COALESCE(x.routing_operation_id,-x.id)=COALESCE(s.routing_operation_id,-s.id))<(SELECT o.completed_qty FROM mrp_work_orders o WHERE o.id=s.work_order_id)
			FROM mrp_work_order_operations s JOIN mrp_work_centers c ON c.id=s.work_center_id WHERE s.work_order_id=$1 AND s.company_id=$2 ORDER BY s.sequence`, id, company)
		if err != nil {
			return nil, err
		}
		type entry struct {
			At                        time.Time
			Kind, SKU, Quantity, Lots string
			By                        string
		}
		history, err := rowsOf[entry](ctx, h, `SELECT * FROM (
				SELECT m.created_at,m.movement_type,p.sku,TRIM_SCALE(m.quantity)::text,COALESCE((SELECT STRING_AGG(DISTINCT x.lot_number,', ') FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots x ON x.id=l.lot_id WHERE t.code='MRP-'||m.movement_type||'-'||m.id||CASE WHEN m.movement_type='SCRAP' THEN '' ELSE '-OUT' END),''),COALESCE(NULLIF(u.name,''),u.email,'')
					FROM mrp_material_movements m JOIN products p ON p.id=m.product_id LEFT JOIN users u ON u.id=m.created_by WHERE m.work_order_id=$1 AND m.company_id=$2
				UNION ALL
				SELECT e.created_at,'RECEIPT',p.sku,TRIM_SCALE(e.quantity)::text,COALESCE((SELECT STRING_AGG(DISTINCT x.lot_number,', ') FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots x ON x.id=l.lot_id WHERE t.code='MRP-RECEIPT-'||e.work_order_id||'-'||e.id),''),COALESCE(NULLIF(u.name,''),u.email,'')
					FROM mrp_production_events e JOIN mrp_work_orders o ON o.id=e.work_order_id JOIN products p ON p.id=o.product_id LEFT JOIN users u ON u.id=e.created_by WHERE e.work_order_id=$1 AND e.company_id=$2) h ORDER BY 1 DESC LIMIT 200`, id, company)
		if err != nil {
			return nil, err
		}
		type back struct { // a delivery
			ID, Outside          int64
			At                   time.Time
			Quantity, Good, Open string // Open is still being inspected
			Accepted, Judging    bool
			InspectionID         *int64
			Inspection           string
		}
		deliveries, err := rowsOf[back](ctx, h, `SELECT d.id,d.subcontract_id,d.received_at,TRIM_SCALE(d.quantity)::text,TRIM_SCALE(d.accepted_quantity)::text,TRIM_SCALE(left_over.quantity)::text,d.accepted_quantity>0,left_over.quantity>0,i.id,COALESCE(i.name,'')
			FROM mrp_subcontract_deliveries d JOIN mrp_subcontract_operations x ON x.id=d.subcontract_id JOIN mrp_work_order_operations o ON o.id=x.operation_id LEFT JOIN qms_inspections i ON i.id=d.qms_inspection_id,LATERAL (SELECT d.quantity-d.accepted_quantity-d.returned_quantity-d.rejected_quantity AS quantity) left_over
			WHERE o.work_order_id=$1 AND d.company_id=$2 AND (d.accepted_quantity>0 OR left_over.quantity>0) ORDER BY d.id`, id, company)
		if err != nil {
			return nil, err
		}
		type sent struct {
			ID                                     int64
			Step, Supplier, Sent, Received, Status string
			Left                                   string
			SentAt                                 time.Time
			Inspecting, Refused                    string
			OrderID                                *int64 // for the service
			OrderNumber                            string
			Cost                                   float64
			Out                                    bool
			Deliveries                             []back `db:"-"`
		}
		outside, err := rowsOf[sent](ctx, h, `SELECT x.id,o.name,s.name,TRIM_SCALE(x.sent_quantity)::text,TRIM_SCALE(x.received_quantity)::text,x.status,TRIM_SCALE(GREATEST(x.sent_quantity-x.received_quantity-x.rejected_quantity,0))::text,x.sent_at,
				TRIM_SCALE(x.inspecting_quantity)::text,TRIM_SCALE(x.rejected_quantity)::text,p.id,COALESCE(p.number,''),x.sent_cost::float8,x.sent_quantity>x.received_quantity+x.rejected_quantity
			FROM mrp_subcontract_operations x JOIN mrp_work_order_operations o ON o.id=x.operation_id JOIN suppliers s ON s.id=x.supplier_id LEFT JOIN pos p ON p.id=x.po_id AND p.company_id=x.company_id WHERE o.work_order_id=$1 AND x.company_id=$2 ORDER BY x.id`, id, company)
		if err != nil {
			return nil, err
		}
		for i := range outside {
			for _, d := range deliveries {
				if d.Outside == outside[i].ID {
					outside[i].Deliveries = append(outside[i].Deliveries, d)
				}
			}
		}
		suppliers, err := choices.NewService(h.pool).Suppliers(ctx, company)
		if err != nil {
			return nil, err
		}
		user, _, _ := ids(r)
		type reported struct {
			ID                   int64
			At                   time.Time
			Step                 string
			Minutes, Good, Scrap string
			Finished             bool
			By                   string
			Own                  bool
			Cost                 float64
			Reversed             *time.Time
			ReversedBy, Reason   string
			Decided              bool // by quality: it stays
		}
		reports, err := rowsOf[reported](ctx, h, `SELECT t.id,t.reported_at,s.name,TRIM_SCALE(t.setup_minutes+t.run_minutes)::text,TRIM_SCALE(t.good_quantity)::text,TRIM_SCALE(t.scrap_quantity)::text,t.finished,COALESCE(NULLIF(u.name,''),u.email,''),t.reported_by=$3,
				COALESCE((SELECT c.amount FROM mrp_work_order_costs c WHERE c.report_id=t.id AND c.reverses IS NULL),0)::float8,t.reversed_at,COALESCE(NULLIF(b.name,''),b.email,''),COALESCE(t.reversed_reason,''),`+decidedAbout+`
			FROM mrp_operation_reports t JOIN mrp_work_order_operations s ON s.id=t.operation_id JOIN users u ON u.id=t.reported_by LEFT JOIN users b ON b.id=t.reversed_by WHERE t.work_order_id=$1 AND t.company_id=$2 ORDER BY t.id DESC LIMIT 200`, id, company, user)
		if err != nil {
			return nil, err
		}
		// What it has cost so far. Goods are those that were received; Left is work that they have not taken.
		type sums struct{ Material, Work, Suppliers, InGoods, Left, Each, Difference float64 }
		costs, err := rowsOf[sums](ctx, h, `WITH x AS (SELECT COALESCE((SELECT SUM(c.extended_amount) FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.work_order_id=$1 AND e.company_id=$2),0) AS material,
				COALESCE((SELECT SUM(amount) FILTER (WHERE report_id IS NOT NULL) FROM mrp_work_order_costs WHERE work_order_id=$1 AND company_id=$2),0) AS work,COALESCE((SELECT SUM(amount) FILTER (WHERE subcontract_id IS NOT NULL) FROM mrp_work_order_costs WHERE work_order_id=$1 AND company_id=$2),0) AS suppliers,
				COALESCE((SELECT SUM(work_cost) FROM mrp_production_events WHERE work_order_id=$1 AND company_id=$2),0) AS taken,COALESCE((SELECT work_left+settled FROM mrp_work_order_roundings WHERE work_order_id=$1 AND company_id=$2 AND closed_at IS NOT NULL),0) AS difference,(SELECT completed_qty FROM mrp_work_orders WHERE id=$1 AND company_id=$2) AS made)
			SELECT material::float8,work::float8,suppliers::float8,(material+taken)::float8,(work+suppliers-taken)::float8,COALESCE((material+taken)/NULLIF(made,0),0)::float8,difference::float8 FROM x`, id, company)
		if err != nil {
			return nil, err
		}
		booked, err := h.booked(ctx, company)
		if err != nil {
			return nil, err
		}
		var gates []Gate
		if h.gates {
			if gates, err = h.decisions.Gates(ctx, company, "WORK_ORDER", id); err != nil {
				return nil, err
			}
		}
		centers, err := rowsOf[choices.Option](ctx, h, `SELECT id,code,name FROM mrp_work_centers WHERE company_id=$1 AND active ORDER BY name,id`, company)
		inspected, err2 := h.inspected(ctx, company, order.ID)
		return map[string]any{"Inspections": inspected, "Gates": gates, "Reports": reports, "Costs": costs[0], "Booked": booked, "Order": order, "Materials": materials, "Steps": steps, "History": history, "Outside": outside, "Suppliers": suppliers, "Centers": centers,
			"Open":     order.Status == "RELEASED" || order.Status == "IN_PROGRESS",
			"HasLeft":  slices.ContainsFunc(materials, func(m orderMaterial) bool { return m.HasLeft }),
			"Holdable": h.HoldCheckerConfigured()}, errors.Join(err, err2)
	})
}

// booked says what is part of the cost of goods in a company.
type booked struct{ Work, Suppliers bool }

func (h *Handler) booked(ctx context.Context, company int64) (b booked, err error) {
	if h.executor == nil {
		return b, nil
	}
	err = pgx.BeginTxFunc(ctx, h.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		c, err := h.executor.costing(ctx, tx, company)
		b = booked{c.work, c.suppliers}
		return err
	})
	return b, err
}

type recipe struct {
	ID                             int64
	Version, Status, Reason, Scrap string
	From                           time.Time
	Until                          *time.Time
	ApprovedBy                     string
	ApprovedAt                     *time.Time
	InForce                        bool
	Lines                          json.RawMessage
}

type recipeLine struct{ Product, Unit, Quantity, Scrap string }

// Materials are the lines of a recipe.
func (r recipe) Materials() (lines []recipeLine) {
	_ = json.Unmarshal(r.Lines, &lines)
	return lines
}

func (h *Handler) recipesPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/recipes.html", "Resep dan langkah kerja / Recipes and steps", func(ctx context.Context, company int64) (map[string]any, error) {
		service := choices.NewService(h.pool)
		product := number(r.URL.Query().Get("product_id"))
		var chosen *choices.Product
		if text := strings.TrimSpace(r.URL.Query().Get("product")); text != "" || product != 0 {
			if product != 0 {
				text = "#" + strconv.FormatInt(product, 10)
			}
			found, err := service.Find(ctx, company, []string{text})
			if err != nil {
				return nil, err
			}
			if p, ok := found[text]; ok {
				chosen = &p
			}
		}
		type made struct {
			ID                 int64
			SKU, Name, Version string
			Drafts             int64
			Steps              bool
		}
		list, err := rowsOf[made](ctx, h, `SELECT p.id,p.sku,p.name,COALESCE(MAX(b.version) FILTER (WHERE b.revision_status='APPROVED' AND b.active AND b.effective_from<=$2 AND (b.effective_to IS NULL OR b.effective_to>=$2)),''),COUNT(*) FILTER (WHERE b.revision_status='DRAFT'),
				EXISTS (SELECT 1 FROM mrp_routings t WHERE t.company_id=$1 AND t.product_id=p.id AND t.active)
			FROM mrp_boms b JOIN products p ON p.id=b.product_id WHERE b.company_id=$1 GROUP BY p.id ORDER BY p.sku LIMIT 500`, company, shared.BusinessToday())
		if err != nil {
			return nil, err
		}
		products, err := service.Products(ctx, company)
		if err != nil {
			return nil, err
		}
		data := map[string]any{"Made": list, "Products": products, "Product": chosen}
		if chosen == nil {
			return data, nil
		}
		revisions, err := rowsOf[recipe](ctx, h, `SELECT b.id,b.version,b.revision_status,COALESCE(b.change_reason,''),TRIM_SCALE(b.scrap_pct)::text,b.effective_from,b.effective_to,COALESCE(NULLIF(u.name,''),u.email,''),b.approved_at,
				b.revision_status='APPROVED' AND b.active AND b.effective_from<=$3 AND (b.effective_to IS NULL OR b.effective_to>=$3),
				COALESCE((SELECT jsonb_agg(jsonb_build_object('Product',p.sku||' — '||p.name,'Unit',COALESCE(n.code,''),'Quantity',TRIM_SCALE(l.quantity)::text,'Scrap',TRIM_SCALE(l.scrap_pct)::text) ORDER BY l.id) FROM mrp_bom_lines l JOIN products p ON p.id=l.component_product_id LEFT JOIN units n ON n.id=p.unit_id WHERE l.bom_id=b.id),'[]')
			FROM mrp_boms b LEFT JOIN users u ON u.id=b.approved_by WHERE b.company_id=$1 AND b.product_id=$2 ORDER BY b.effective_from DESC,b.id DESC LIMIT 50`, company, chosen.ID, shared.BusinessToday())
		if err != nil {
			return nil, err
		}
		type step struct {
			Sequence              int
			Code, Name, Workplace string
			CenterID              int64
			Setup, Run, Yield     string
			PerPiece              bool
		}
		steps, err := rowsOf[step](ctx, h, `SELECT s.sequence,s.code,s.name,c.name,c.id,TRIM_SCALE(s.setup_minutes)::text,TRIM_SCALE(s.run_minutes)::text,TRIM_SCALE(s.yield_pct)::text,s.per_piece
			FROM mrp_routing_operations s JOIN mrp_work_centers c ON c.id=s.work_center_id WHERE s.routing_id=(SELECT id FROM mrp_routings WHERE company_id=$1 AND product_id=$2 AND active ORDER BY id DESC LIMIT 1) ORDER BY s.sequence`, company, chosen.ID)
		if err != nil {
			return nil, err
		}
		type routing struct{ Code, Version string }
		routings, err := rowsOf[routing](ctx, h, `SELECT code,version FROM mrp_routings WHERE company_id=$1 AND product_id=$2 ORDER BY active DESC,id DESC LIMIT 1`, company, chosen.ID)
		if err != nil {
			return nil, err
		}
		centers, err := rowsOf[choices.Option](ctx, h, `SELECT id,code,name FROM mrp_work_centers WHERE company_id=$1 AND active ORDER BY name,id`, company)
		data["Revisions"], data["Steps"], data["Centers"], data["Blank"], data["Next"] = revisions, steps, centers, recipeLine{}, "v"+strconv.Itoa(len(revisions)+1)
		if len(steps) == 0 {
			data["Steps"] = []step{{Yield: "100", PerPiece: true}}
		}
		data["BlankStep"], data["HasSteps"] = step{Yield: "100", PerPiece: true}, len(steps) > 0
		data["NextRouting"] = "v1"
		if len(routings) > 0 {
			data["Routing"], data["NextRouting"] = routings[0], routings[0].Version+"."+shared.BusinessToday().Format("060102")
		}
		if len(revisions) > 0 {
			data["Latest"] = revisions[0]
		}
		gates := map[int64][]Gate{}
		for _, r := range revisions {
			if h.gates && r.Status == BOMRevisionDraft && err == nil {
				gates[r.ID], err = h.decisions.Gates(ctx, company, "BOM", r.ID)
			}
		}
		data["Gates"] = gates
		return data, err
	})
}

func (h *Handler) workplacesPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/workplaces.html", "Tempat kerja / Workplaces", func(ctx context.Context, company int64) (map[string]any, error) {
		type shift struct {
			Weekday           int
			Start, End, Hours string
		}
		type special struct {
			Date        time.Time
			Type, Hours string
			Note        string
		}
		type center struct {
			ID                int64
			Code, Name, Hours string
			Active            bool
			Rate              string
		}
		type full struct {
			center
			Shifts   []shift
			Specials []special
		}
		centers, err := rowsOf[center](ctx, h, `SELECT id,code,name,TRIM_SCALE(capacity_hours_per_day)::text,active,COALESCE(TRIM_SCALE(hourly_rate)::text,'') FROM mrp_work_centers WHERE company_id=$1 ORDER BY active DESC,name,id LIMIT 200`, company)
		if err != nil {
			return nil, err
		}
		list := make([]full, len(centers))
		for i, c := range centers {
			list[i].center = c
			if list[i].Shifts, err = rowsOf[shift](ctx, h, `SELECT weekday::int,TO_CHAR(start_time,'HH24:MI'),TO_CHAR(end_time,'HH24:MI'),TRIM_SCALE(capacity_hours)::text FROM mrp_work_center_shifts WHERE work_center_id=$1 AND company_id=$2 AND active ORDER BY (weekday+6)%7,start_time`, c.ID, company); err != nil {
				return nil, err
			}
			if list[i].Specials, err = rowsOf[special](ctx, h, `SELECT exception_date,exception_type,TRIM_SCALE(capacity_hours)::text,note FROM mrp_work_center_calendar_exceptions WHERE work_center_id=$1 AND company_id=$3 AND exception_date>=$2 ORDER BY exception_date LIMIT 60`, c.ID, shared.BusinessToday(), company); err != nil {
				return nil, err
			}
		}
		type place struct {
			ID                              int64
			Name, Warehouse, WIP, Workplace string
		}
		places, err := rowsOf[place](ctx, h, `SELECT l.id,l.name,w.name,x.name,COALESCE(c.name,'') FROM mrp_wip_locations l JOIN warehouses w ON w.id=l.warehouse_id JOIN warehouses x ON x.id=l.wip_warehouse_id LEFT JOIN mrp_work_centers c ON c.id=l.work_center_id WHERE l.company_id=$1 AND l.active ORDER BY w.name,l.work_center_id NULLS FIRST,l.id LIMIT 500`, company)
		if err != nil {
			return nil, err
		}
		booked, err := h.booked(ctx, company)
		if err != nil {
			return nil, err
		}
		warehouses, err := choices.NewService(h.pool).Warehouses(ctx, company)
		return map[string]any{"Centers": list, "Places": places, "Warehouses": warehouses, "Booked": booked, "Rated": slices.ContainsFunc(centers, func(c center) bool { return c.Rate != "" })}, err
	})
}

// finding is an exception with what its explanation says.
type finding struct {
	ID                                        int64
	Severity, Status, SKU, Product, Warehouse string
	Order                                     string
	OrderID                                   *int64
	RecommendationID                          *int64
	Due                                       *time.Time
	Explanation                               json.RawMessage
	Owner, Comment                            string
	Reason, For, Supply, Quantity             string
	Comes                                     *time.Time
	New                                       bool // not found by the run before the last
}

func (h *Handler) findings(ctx context.Context, company int64, where string) ([]finding, error) {
	type row struct {
		ID                                        int64
		Severity, Status, SKU, Product, Warehouse string
		Order                                     string
		OrderID, RecommendationID                 *int64
		Due                                       *time.Time
		Explanation                               json.RawMessage
		Owner, Comment                            string
		New                                       bool
	}
	rows, err := rowsOf[row](ctx, h, `SELECT e.id,e.severity,e.status,COALESCE(p.sku,''),COALESCE(p.name,''),COALESCE(w.name,''),COALESCE(o.number,''),o.id,CASE WHEN r.status='PLANNED' THEN r.id END,e.due_date,e.explanation,COALESCE(NULLIF(u.name,''),u.email,''),e.comment,
			COALESCE(e.created_at>=(SELECT x.created_at FROM mrp_planning_runs x WHERE x.company_id=$1 ORDER BY x.id DESC LIMIT 1),FALSE) AND starts_with(e.fingerprint,'planning:') AND (SELECT COUNT(*) FROM (SELECT 1 FROM mrp_planning_runs x WHERE x.company_id=$1 LIMIT 2) two)=2
		FROM mrp_exceptions e LEFT JOIN products p ON p.id=e.product_id LEFT JOIN warehouses w ON w.id=e.warehouse_id LEFT JOIN mrp_work_orders o ON o.id=e.work_order_id LEFT JOIN mrp_planning_recommendations r ON r.id=e.recommendation_id LEFT JOIN users u ON u.id=e.owner_id
		WHERE e.company_id=$1 AND `+where+` ORDER BY CASE e.severity WHEN 'CRITICAL' THEN 1 WHEN 'HIGH' THEN 2 WHEN 'MEDIUM' THEN 3 ELSE 4 END,e.due_date NULLS LAST,e.id LIMIT 200`, company)
	if err != nil {
		return nil, err
	}
	list := make([]finding, len(rows))
	for i, r := range rows {
		f := finding{ID: r.ID, Severity: r.Severity, Status: r.Status, SKU: r.SKU, Product: r.Product, Warehouse: r.Warehouse, Order: r.Order, OrderID: r.OrderID, RecommendationID: r.RecommendationID, Due: r.Due, Owner: r.Owner, Comment: r.Comment, New: r.New}
		var said struct {
			Reason        string    `json:"reason"`
			Quantity      float64   `json:"quantity"`
			For           string    `json:"demand_source"`
			Supply        string    `json:"supply"`
			AvailableDate time.Time `json:"available_date"`
		}
		_ = json.Unmarshal(r.Explanation, &said)
		f.Reason, f.For, f.Supply = said.Reason, said.For, said.Supply
		if said.Quantity != 0 {
			f.Quantity = strconv.FormatFloat(said.Quantity, 'f', -1, 64)
		}
		if !said.AvailableDate.IsZero() {
			f.Comes = &said.AvailableDate
		}
		list[i] = f
	}
	return list, nil
}

func (h *Handler) planningPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/planning.html", "Perencanaan / Planning", func(ctx context.Context, company int64) (map[string]any, error) {
		type run struct {
			ID                    int64
			AsOf                  time.Time
			At                    time.Time
			By                    string
			Timetable             bool
			NewOrders, NewFinding *int
			Before                *time.Time
		}
		runs, err := rowsOf[run](ctx, h, `SELECT x.id,x.as_of_date,x.created_at,COALESCE(NULLIF(u.name,''),u.email,''),x.scheduled_for IS NOT NULL,x.new_orders,x.new_findings,(SELECT b.created_at FROM mrp_planning_runs b WHERE b.company_id=x.company_id AND b.id<x.id ORDER BY b.id DESC LIMIT 1)
			FROM mrp_planning_runs x LEFT JOIN users u ON u.id=x.created_by WHERE x.company_id=$1 ORDER BY x.id DESC LIMIT 10`, company)
		if err != nil {
			return nil, err
		}
		type timetable struct {
			Active   bool
			Weekdays []int32
			At       string
			Failed   *time.Time
			By       string
		}
		tables, err := rowsOf[timetable](ctx, h, `SELECT t.active,t.weekdays,TO_CHAR(t.runs_at,'HH24:MI'),t.failed_at,COALESCE(NULLIF(u.name,''),u.email,'') FROM mrp_planning_timetables t JOIN users u ON u.id=t.updated_by WHERE t.company_id=$1`, company)
		if err != nil {
			return nil, err
		}
		if len(tables) == 0 {
			tables = []timetable{{Weekdays: []int32{1, 2, 3, 4, 5}, At: "05:30"}}
		}
		type weekday struct {
			Day    int
			Chosen bool
		}
		var week []weekday
		for _, day := range []int{1, 2, 3, 4, 5, 6, 0} {
			week = append(week, weekday{day, slices.Contains(tables[0].Weekdays, int32(day))})
		}
		type order struct {
			ID                                  int64
			SKU, Product, Unit, Warehouse, Type string
			Quantity                            string
			Release, Due                        time.Time
			For                                 string
			Late                                bool
			Status                              string
			WorkOrderID                         *int64
			WorkOrder, Request                  string
			Elsewhere                           string
			New                                 bool
			Total                               int64
		}
		data := map[string]any{"Runs": runs, "Timetable": tables[0], "Week": week}
		var orders []order
		if len(runs) > 0 {
			data["Run"] = runs[0]
			orders, err = rowsOf[order](ctx, h, `SELECT r.id,p.sku,p.name,COALESCE(u.code,''),w.name,r.order_type,TRIM_SCALE(r.quantity)::text,r.release_date,r.due_date,r.demand_source_ref,r.late,r.status,o.id,COALESCE(o.number,''),COALESCE(q.number,''),
					COALESCE((SELECT STRING_AGG(TRIM_SCALE(b.qty)||' · '||x.name,', ' ORDER BY b.qty DESC) FROM inventory_balances b JOIN warehouses x ON x.id=b.warehouse_id JOIN branches y ON y.id=x.branch_id AND y.company_id=$1 WHERE b.product_id=r.product_id AND b.warehouse_id<>r.warehouse_id AND b.qty>0 AND NOT EXISTS (SELECT 1 FROM mrp_wip_locations l WHERE l.wip_warehouse_id=b.warehouse_id)),''),NOT `+inRunBefore+` AND EXISTS (SELECT 1 FROM mrp_planning_runs x WHERE x.company_id=$1 AND x.id<r.run_id),COUNT(*) OVER ()
				FROM mrp_planning_recommendations r JOIN products p ON p.id=r.product_id LEFT JOIN units u ON u.id=p.unit_id JOIN warehouses w ON w.id=r.warehouse_id LEFT JOIN mrp_work_orders o ON o.id=r.firmed_work_order_id LEFT JOIN prs q ON q.id=r.firmed_pr_id
				WHERE r.run_id=$2 ORDER BY r.status='PLANNED' DESC,r.release_date,p.sku,r.id LIMIT 300`, company, runs[0].ID)
			if err != nil {
				return nil, err
			}
			for i := range orders {
				orders[i].For = strings.ReplaceAll(orders[i].For, SafetyStockRef, "stok pengaman / safety stock")
			}
		}
		if data["Findings"], err = h.findings(ctx, company, `e.status IN ('OPEN','ASSIGNED')`); err != nil {
			return nil, err
		}
		if data["LeftOut"], err = h.findings(ctx, company, `e.resolved_action='leave_out'`); err != nil {
			return nil, err
		}
		type rule struct {
			ProductID, WarehouseID        int64
			SKU, Product, Warehouse, Type string
			LeadDays                      int
			Safety, LotRule, Lot          string
		}
		rules, err := rowsOf[rule](ctx, h, `SELECT r.product_id,r.warehouse_id,p.sku,p.name,w.name,r.order_type,r.lead_days,TRIM_SCALE(r.safety_stock)::text,r.lot_sizing,TRIM_SCALE(r.lot_quantity)::text FROM mrp_product_planning_policies r JOIN products p ON p.id=r.product_id JOIN warehouses w ON w.id=r.warehouse_id WHERE r.company_id=$1 AND r.active ORDER BY p.sku,w.name LIMIT 1000`, company)
		if err != nil {
			return nil, err
		}
		service := choices.NewService(h.pool)
		if data["Products"], err = service.Products(ctx, company); err != nil {
			return nil, err
		}
		if data["Colleagues"], err = service.Colleagues(ctx, company); err != nil {
			return nil, err
		}
		data["Orders"], data["Rules"] = orders, rules
		data["Warehouses"], err = service.Warehouses(ctx, company)
		return data, err
	})
}

func (h *Handler) schedulePage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/schedule.html", "Jadwal produksi / Production schedule", func(ctx context.Context, company int64) (map[string]any, error) {
		type job struct {
			ID, CenterID, OrderID               int64
			Workplace, Order, SKU, Step, Status string
			Minutes                             float64
			Start, End, Due                     *time.Time
			Manual, Late                        bool
			Problem                             string
		}
		jobs, err := rowsOf[job](ctx, h, `SELECT s.id,c.id,o.id,c.name,o.number,p.sku,s.name,s.status,GREATEST(s.planned_setup_minutes-s.actual_setup_minutes,0)::float8+GREATEST(s.planned_run_minutes-s.actual_run_minutes,0)::float8,s.scheduled_start_at,s.scheduled_end_at,o.planned_due_date,s.schedule_manual,
				COALESCE((s.scheduled_end_at AT TIME ZONE 'Asia/Jakarta')::date>o.planned_due_date,FALSE),COALESCE((SELECT x.detail FROM mrp_schedule_exceptions x WHERE x.operation_id=s.id AND x.resolved_at IS NULL AND x.exception_type<>'LATE' ORDER BY x.id DESC LIMIT 1),'')
			FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id=s.work_order_id AND o.status IN ('RELEASED','IN_PROGRESS') JOIN products p ON p.id=o.product_id JOIN mrp_work_centers c ON c.id=s.work_center_id
			WHERE s.company_id=$1 AND s.status<>'COMPLETED' ORDER BY c.name,c.id,s.scheduled_start_at NULLS FIRST,o.planned_due_date NULLS LAST,s.id LIMIT 500`, company)
		if err != nil {
			return nil, err
		}
		type center struct {
			Name string
			Jobs []job
			// Load is the work of the next two weeks against the hours that there are.
			Load, Hours float64
		}
		var centers []center
		ends := here(shared.BusinessToday()).AddDate(0, 0, 14)
		tx, err := h.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		capacity, err := loadCapacity(ctx, tx, company, shared.BusinessToday(), 14)
		if err != nil {
			return nil, err
		}
		hours := map[int64]float64{}
		for _, day := range capacity {
			hours[day.WorkCenterID] += day.Hours
		}
		last := int64(0)
		for _, j := range jobs {
			if j.CenterID != last {
				last = j.CenterID
				centers = append(centers, center{Name: j.Workplace, Hours: hours[j.CenterID]})
			}
			c := &centers[len(centers)-1]
			c.Jobs = append(c.Jobs, j)
			if j.Start != nil && j.Start.Before(ends) {
				c.Load += j.Minutes / 60
			}
		}
		places, err := rowsOf[choices.Option](ctx, h, `SELECT id,code,name FROM mrp_work_centers WHERE company_id=$1 AND active ORDER BY name,id`, company)
		return map[string]any{"Centers": centers, "Places": places, "Shown": len(jobs)}, err
	})
}

// tracePage answers where a lot of finished goods came from, and where a lot of material went.
func (h *Handler) tracePage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/trace.html", "Asal dan tujuan lot / Where lots came from and went", func(ctx context.Context, company int64) (map[string]any, error) {
		lot := strings.TrimSpace(r.URL.Query().Get("lot"))
		type use struct {
			OrderID                                   int64
			Order, Made, MadeLots, Material, UsedLots string
			Quantity                                  string
			At                                        *time.Time
			Assumed                                   bool
		}
		data := map[string]any{"Lot": lot}
		if lot == "" {
			return data, nil
		}
		// Orders that made the lot, or used it: the codes of the stock movements name them. People write codes, too.
		uses, err := rowsOf[use](ctx, h, `WITH about AS MATERIALIZED (
				SELECT DISTINCT o.id AS work_order_id FROM inventory_lots x JOIN inventory_tx_lines l ON l.lot_id=x.id JOIN inventory_tx t ON t.id=l.tx_id
					JOIN mrp_work_orders o ON o.company_id=$1 AND o.id=CASE WHEN t.code~'^MRP-WIP-CONSUME-[0-9]{1,18}-[0-9]+-' THEN SPLIT_PART(t.code,'-',4)::bigint WHEN t.code~'^MRP-RECEIPT-[0-9]{1,18}-[0-9]+$' THEN SPLIT_PART(t.code,'-',3)::bigint END
				WHERE UPPER(x.lot_number)=UPPER($2) ORDER BY o.id DESC LIMIT 300),
			events AS (SELECT e.* FROM mrp_production_events e JOIN about a ON a.work_order_id=e.work_order_id WHERE e.company_id=$1),
			moved AS (
				SELECT e.work_order_id,l.product_id,x.lot_number,-l.qty AS qty,l.lot_assumed,FALSE AS made,e.created_at FROM events e JOIN mrp_production_receipt_costs c ON c.production_event_id=e.id
					JOIN inventory_tx t ON t.code='MRP-WIP-CONSUME-'||e.work_order_id||'-'||e.id||'-'||c.component_product_id||CASE WHEN c.part>1 THEN '-'||c.part ELSE '' END JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots x ON x.id=l.lot_id
				UNION ALL
				SELECT e.work_order_id,l.product_id,x.lot_number,l.qty,FALSE,TRUE,e.created_at FROM events e JOIN inventory_tx t ON t.code='MRP-RECEIPT-'||e.work_order_id||'-'||e.id JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots x ON x.id=l.lot_id)
			SELECT o.id,o.number,g.sku||' · '||g.name,COALESCE((SELECT STRING_AGG(DISTINCT m.lot_number,', ') FROM moved m WHERE m.work_order_id=o.id AND m.made),''),COALESCE(p.sku||' · '||p.name,''),COALESCE(u.lots,''),COALESCE(TRIM_SCALE(u.qty)::text,''),u.at,COALESCE(u.assumed,FALSE)
			FROM about a JOIN mrp_work_orders o ON o.id=a.work_order_id AND o.company_id=$1 JOIN products g ON g.id=o.product_id
				LEFT JOIN LATERAL (SELECT m.product_id,STRING_AGG(DISTINCT m.lot_number,', ') AS lots,SUM(m.qty) AS qty,MAX(m.created_at) AS at,BOOL_OR(m.lot_assumed) AS assumed FROM moved m WHERE m.work_order_id=o.id AND NOT m.made GROUP BY m.product_id) u ON TRUE LEFT JOIN products p ON p.id=u.product_id
			ORDER BY o.id DESC,p.sku LIMIT 300`, company, lot)
		data["Uses"] = uses
		return data, err
	})
}

func (h *Handler) qualityPage(w http.ResponseWriter, r *http.Request) {
	overview.Handler(productionQuality, h.pool, h.templates, h.csrf, h.rbac, slog.Default())(w, r)
}

// period reads the days of the analytics; the last 30 without any.
func period(r *http.Request) (from, to time.Time) {
	to = shared.BusinessToday()
	if day, err := dayOf(r.URL.Query().Get("to")); err == nil && day != nil {
		to = *day
	}
	from = to.AddDate(0, 0, -29)
	if day, err := dayOf(r.URL.Query().Get("from")); err == nil && day != nil && !day.After(to) {
		from = *day
	}
	return from, to
}

func (h *Handler) analyticsPage(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, "pages/mrp/analytics.html", "Hasil produksi / Production results", func(ctx context.Context, company int64) (map[string]any, error) {
		from, to := period(r)
		center, product := number(r.URL.Query().Get("work_center_id")), number(r.URL.Query().Get("product_id"))
		metrics, err := h.analytics.Metrics(ctx, company, center, product, from, to)
		if err != nil {
			return nil, err
		}
		lines, err := h.analytics.ByWorkplace(ctx, company, center, product, from, to)
		if err != nil {
			return nil, err
		}
		centers, err := rowsOf[choices.Option](ctx, h, `SELECT id,code,name FROM mrp_work_centers WHERE company_id=$1 ORDER BY name,id`, company)
		return map[string]any{"Metrics": metrics, "Lines": lines, "From": from, "To": to, "Center": center, "Centers": centers, "Query": fmt.Sprintf("from=%s&to=%s&work_center_id=%d&product_id=%d", from.Format(time.DateOnly), to.Format(time.DateOnly), center, product)}, err
	})
}

// inspected lists the inspections of an order, where quality hears of its steps and goods.
func (h *Handler) inspected(ctx context.Context, company, order int64) ([]inventory.Inspected, error) {
	if h.quality == nil {
		return nil, nil
	}
	return h.quality.InspectionsOf(ctx, company, true, order)
}
