package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type PlanningPolicyInput struct {
	ProductID   int64
	WarehouseID int64
	OrderType   PlanningOrderType
	LeadDays    int
	SafetyStock float64
	LotSizing   LotSizingRule
	LotQuantity float64
	Inactive    bool // the product is not planned in this warehouse any more
}

type PlanningRun struct {
	ID              int64
	CompanyID       int64
	AsOfDate        time.Time
	Status          string
	CreatedBy       int64
	CreatedAt       time.Time
	Recommendations []PlanningRecommendation
	Issues          []PlanningIssue

	newOrders, newFindings int // that the run before did not have
}

// FirmedRecommendation is the durable result of converting a planning
// recommendation into an executable purchasing or production document.
// Repeating the same request returns these links without creating duplicates.
type FirmedRecommendation struct {
	RecommendationID  int64  `json:"recommendation_id"`
	Status            string `json:"status"`
	WorkOrderID       *int64 `json:"work_order_id,omitempty"`
	PurchaseRequestID *int64 `json:"purchase_request_id,omitempty"`
}

// PlanningRunService snapshots operational demand and supply before using the
// pure netting engine. The snapshot makes each recommendation explainable and
// reproducible after inventory or sales data later changes.
type PlanningRunService struct{ pool *pgxpool.Pool }

func NewPlanningRunService(pool *pgxpool.Pool) *PlanningRunService {
	return &PlanningRunService{pool: pool}
}

func (s *PlanningRunService) CreatePolicy(ctx context.Context, companyID, actorID int64, input PlanningPolicyInput) (PlanningPolicy, error) {
	if input.LotSizing == "" {
		input.LotSizing = LotForLot
	}
	policy := PlanningPolicy{
		PlanningKey: PlanningKey{ProductID: input.ProductID, WarehouseID: input.WarehouseID},
		OrderType:   input.OrderType, LeadDays: input.LeadDays, SafetyStock: input.SafetyStock,
		LotSizing: input.LotSizing, LotQuantity: input.LotQuantity,
	}
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 {
		return PlanningPolicy{}, ErrInvalidPlanningInput
	}
	if !validPlanningPolicy(policy) {
		return PlanningPolicy{}, refuse("Isi produk, gudang, dan cara pengadaan. Aturan lot selain sesuai kebutuhan perlu jumlah lot. / Enter the product, the warehouse and how it is replenished. Lot rules other than as needed take the size of a lot.")
	}

	var out PlanningPolicy
	err := s.pool.QueryRow(ctx, `
		INSERT INTO mrp_product_planning_policies(company_id,product_id,warehouse_id,order_type,lead_days,safety_stock,lot_sizing,lot_quantity,created_by,active)
		SELECT $1,p.id,w.id,$4,$5,$6,$7,$8,$9,NOT $10
		FROM products p
		JOIN warehouses w ON w.id=$3
		JOIN branches b ON b.id=w.branch_id AND b.company_id=$1
		WHERE p.id=$2 AND COALESCE(p.company_id,$1)=$1
		ON CONFLICT (company_id,product_id,warehouse_id) DO UPDATE
		SET order_type=EXCLUDED.order_type,lead_days=EXCLUDED.lead_days,safety_stock=EXCLUDED.safety_stock,
		    lot_sizing=EXCLUDED.lot_sizing,lot_quantity=EXCLUDED.lot_quantity,active=EXCLUDED.active,updated_at=NOW()
		RETURNING product_id,warehouse_id,order_type,lead_days,safety_stock::float8,lot_sizing,lot_quantity::float8`,
		companyID, input.ProductID, input.WarehouseID, input.OrderType, input.LeadDays, input.SafetyStock, input.LotSizing, input.LotQuantity, actorID, input.Inactive,
	).Scan(&out.ProductID, &out.WarehouseID, &out.OrderType, &out.LeadDays, &out.SafetyStock, &out.LotSizing, &out.LotQuantity)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanningPolicy{}, ErrNotFound
	}
	return out, err
}

// lockPlanning makes planning runs and firming of a company follow each other: what one of them orders is a supply for the
// next.
func lockPlanning(ctx context.Context, tx pgx.Tx, companyID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mrp-planning',$1))`, companyID)
	return err
}

// Run plans a company as of a day. Recommendations of earlier runs that nobody has firmed are dismissed, and exceptions
// of planning that are not true any more are resolved.
func (s *PlanningRunService) Run(ctx context.Context, companyID, actorID int64, asOf time.Time) (PlanningRun, error) {
	return s.run(ctx, companyID, actorID, asOf, time.Time{})
}

// run plans a company for somebody, or for a time of its timetable.
func (s *PlanningRunService) run(ctx context.Context, companyID, actorID int64, asOf, slot time.Time) (PlanningRun, error) {
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 {
		return PlanningRun{}, ErrInvalidPlanningInput
	}
	asOf = planningDay(asOf)
	if asOf.IsZero() {
		return PlanningRun{}, ErrInvalidPlanningInput
	}
	var run PlanningRun
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPlanning(ctx, tx, companyID); err != nil {
			return err
		}
		var scheduled any
		if !slot.IsZero() {
			if err := takeSlot(ctx, tx, companyID, slot); err != nil {
				return err
			}
			scheduled = slot
		} else if _, err := tx.Exec(ctx, `UPDATE mrp_planning_timetables SET failed_at=NULL WHERE company_id=$1 AND failed_at IS NOT NULL`, companyID); err != nil { // there is a newer result than that of the run that failed
			return err
		}
		input, notes, err := loadPlanningInput(ctx, tx, companyID, asOf)
		if err != nil {
			return err
		}
		result, err := Plan(input)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(input)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_planning_recommendations r SET status='DISMISSED' FROM mrp_planning_runs x WHERE x.id=r.run_id AND x.company_id=$1 AND r.status='PLANNED'`, companyID); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO mrp_planning_runs(company_id,as_of_date,status,input_snapshot,created_by,scheduled_for) VALUES($1,$2,'COMPLETED',$3::jsonb,$4,$5) RETURNING id,company_id,as_of_date::timestamptz,status,created_by,created_at`, companyID, asOf, string(snapshot), actorID, scheduled).Scan(&run.ID, &run.CompanyID, &run.AsOfDate, &run.Status, &run.CreatedBy, &run.CreatedAt)
		if err != nil {
			return err
		}
		recommendations := map[string]int64{}
		of := func(key PlanningKey, due time.Time) string {
			return fmt.Sprint(key.ProductID, key.WarehouseID, due.Format(time.DateOnly))
		}
		orders, err := json.Marshal(append([]PlanningRecommendation{}, result.Recommendations...))
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `INSERT INTO mrp_planning_recommendations(run_id,product_id,warehouse_id,order_type,quantity,release_date,due_date,demand_source_ref,late)
			SELECT $1,(r->>'ProductID')::bigint,(r->>'WarehouseID')::bigint,r->>'OrderType',(r->>'Quantity')::numeric,(r->>'ReleaseDate')::date,(r->>'DueDate')::date,r->>'DemandSourceRef',(r->>'Late')::boolean
			FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS x(r,place) ORDER BY place RETURNING id,product_id,warehouse_id,due_date`, run.ID, string(orders))
		if err != nil {
			return err
		}
		var id int64
		var key PlanningKey
		var due time.Time
		if _, err := pgx.ForEachRow(rows, []any{&id, &key.ProductID, &key.WarehouseID, &due}, func() error {
			recommendations[of(key, due)] = id
			return nil
		}); err != nil {
			return err
		}
		run.Recommendations, run.Issues = result.Recommendations, append(notes, result.Issues...)
		var found []Exception
		var still []string
		seen := map[string]int{}
		for _, issue := range run.Issues {
			e := PlanningException(companyID, issue)
			if id := recommendations[of(issue.PlanningKey, issue.DueDate)]; issue.Reason == ReasonLateOrder && id != 0 {
				e.RecommendationID = &id
			}
			if seen[e.Fingerprint]++; seen[e.Fingerprint] > 1 { // the same on another day
				e.Fingerprint += fmt.Sprintf("#%d", seen[e.Fingerprint])
			}
			found, still = append(found, e), append(still, e.Fingerprint)
		}
		if err := upsertExceptions(ctx, tx, companyID, found); err != nil {
			return err
		}
		if err := resolveOthers(ctx, tx, companyID, "planning:", still); err != nil {
			return err
		}
		return countNews(ctx, tx, &run)
	})
	return run, err
}

// FirmRecommendation converts one planned recommendation to a draft work
// order (MAKE) or purchase request (BUY). Locking the recommendation makes
// the conversion safe to retry and prevents duplicate downstream documents.
func (s *PlanningRunService) FirmRecommendation(ctx context.Context, companyID, actorID, recommendationID int64) (FirmedRecommendation, error) {
	if s == nil || s.pool == nil || companyID <= 0 || actorID <= 0 || recommendationID <= 0 {
		return FirmedRecommendation{}, ErrInvalidPlanningInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FirmedRecommendation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPlanning(ctx, tx, companyID); err != nil {
		return FirmedRecommendation{}, err
	}

	var recommendation struct {
		ProductID, WarehouseID int64
		OrderType              PlanningOrderType
		Quantity               float64
		ReleaseDate, DueDate   time.Time
		Status                 string
		WorkOrderID, PRID      *int64
	}
	err = tx.QueryRow(ctx, `
		SELECT recommendation.product_id,recommendation.warehouse_id,recommendation.order_type,
		       recommendation.quantity::float8,recommendation.release_date::timestamptz,
		       recommendation.due_date::timestamptz,recommendation.status,
		       recommendation.firmed_work_order_id,recommendation.firmed_pr_id
		FROM mrp_planning_recommendations recommendation
		JOIN mrp_planning_runs run ON run.id=recommendation.run_id
		WHERE recommendation.id=$1 AND run.company_id=$2
		FOR UPDATE`, recommendationID, companyID,
	).Scan(
		&recommendation.ProductID, &recommendation.WarehouseID, &recommendation.OrderType,
		&recommendation.Quantity, &recommendation.ReleaseDate, &recommendation.DueDate, &recommendation.Status,
		&recommendation.WorkOrderID, &recommendation.PRID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return FirmedRecommendation{}, ErrNotFound
	}
	if err != nil {
		return FirmedRecommendation{}, err
	}
	out := FirmedRecommendation{
		RecommendationID:  recommendationID,
		Status:            recommendation.Status,
		WorkOrderID:       recommendation.WorkOrderID,
		PurchaseRequestID: recommendation.PRID,
	}
	if recommendation.Status == "FIRMED" {
		if err := tx.Commit(ctx); err != nil {
			return FirmedRecommendation{}, err
		}
		return out, nil
	}
	if recommendation.Status != "PLANNED" || recommendation.Quantity <= 0 {
		return FirmedRecommendation{}, refuse("Rekomendasi ini dari perencanaan yang lama; lihat yang terbaru / This recommendation is of an earlier run; look at the latest one")
	}
	starts := recommendation.ReleaseDate
	if today := shared.BusinessToday(); starts.Before(today) {
		starts = today
	}

	switch recommendation.OrderType {
	case PlanningOrderMake:
		number, err := shared.NextDocumentNumber(ctx, tx, shared.ProductionOrderNumbers, companyID, shared.BusinessToday())
		if err != nil {
			return FirmedRecommendation{}, err
		}
		var workOrderID int64
		err = tx.QueryRow(ctx, `INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,status,created_by,planned_start_date,planned_due_date,planning_recommendation_id)
			SELECT b.company_id,$9,b.product_id,b.id,$8,$5,'DRAFT',$6,$3,$4,$7 FROM mrp_boms b
			WHERE b.company_id=$1 AND b.product_id=$2 AND b.active AND b.revision_status='APPROVED' AND b.effective_from<=$3 AND (b.effective_to IS NULL OR b.effective_to>=$3) ORDER BY b.effective_from DESC,b.id DESC LIMIT 1 RETURNING id`,
			companyID, recommendation.ProductID, starts, recommendation.DueDate, recommendation.Quantity, actorID, recommendationID, recommendation.WarehouseID, number).Scan(&workOrderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return FirmedRecommendation{}, errNoRecipe
		}
		if err != nil {
			return FirmedRecommendation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE mrp_planning_recommendations SET status='FIRMED',firmed_work_order_id=$1 WHERE id=$2`, workOrderID, recommendationID); err != nil {
			return FirmedRecommendation{}, err
		}
		out.Status = "FIRMED"
		out.WorkOrderID = &workOrderID

	case PlanningOrderBuy:
		number, err := shared.NextDocumentNumber(ctx, tx, shared.PurchaseRequestNumbers, companyID, shared.BusinessToday())
		if err != nil {
			return FirmedRecommendation{}, err
		}
		// A request has no field for the warehouse, so its line says it to whoever orders.
		var prID int64
		err = tx.QueryRow(ctx, `WITH made AS (INSERT INTO prs(number,request_by,status,note,company_id,supplier_id)
				SELECT $5,$3,'DRAFT','Perencanaan / Planning',$1,(SELECT s.id FROM suppliers s WHERE s.id=p.preferred_supplier_id AND COALESCE(s.company_id,$1)=$1) FROM products p WHERE p.id=$2 AND COALESCE(p.company_id,$1)=$1 RETURNING id)
			INSERT INTO pr_lines(pr_id,product_id,qty,note) SELECT made.id,$2,r.quantity,w.name||', '||TO_CHAR(r.due_date,'YYYY-MM-DD')||' ('||r.demand_source_ref||')' FROM made,mrp_planning_recommendations r JOIN warehouses w ON w.id=r.warehouse_id WHERE r.id=$4 RETURNING pr_id`,
			companyID, recommendation.ProductID, actorID, recommendationID, number).Scan(&prID)
		if errors.Is(err, pgx.ErrNoRows) {
			return FirmedRecommendation{}, ErrNotFound
		}
		if err != nil {
			return FirmedRecommendation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE mrp_planning_recommendations SET status='FIRMED',firmed_pr_id=$1 WHERE id=$2`, prID, recommendationID); err != nil {
			return FirmedRecommendation{}, err
		}
		out.Status = "FIRMED"
		out.PurchaseRequestID = &prID

	default:
		return FirmedRecommendation{}, ErrInvalidState
	}
	if err := tx.Commit(ctx); err != nil {
		return FirmedRecommendation{}, err
	}
	return out, nil
}

// loadPlanningInput reads what is needed and what is there or on its way. It also returns what somebody should look
// at before believing the plan.
func loadPlanningInput(ctx context.Context, tx pgx.Tx, companyID int64, asOf time.Time) (PlanningInput, []PlanningIssue, error) {
	input := PlanningInput{AsOf: asOf}
	var notes []PlanningIssue
	fail := func(err error) (PlanningInput, []PlanningIssue, error) { return PlanningInput{}, nil, err }

	rows, err := tx.Query(ctx, `SELECT r.product_id,r.warehouse_id,r.order_type,r.lead_days,r.safety_stock::float8,r.lot_sizing,r.lot_quantity::float8
		FROM mrp_product_planning_policies r JOIN products p ON p.id=r.product_id AND COALESCE(p.company_id,$1)=$1 JOIN warehouses w ON w.id=r.warehouse_id JOIN branches b ON b.id=w.branch_id AND b.company_id=$1
		WHERE r.company_id=$1 AND r.active ORDER BY r.product_id,r.warehouse_id`, companyID)
	if err != nil {
		return fail(err)
	}
	input.Policies, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (p PlanningPolicy, err error) {
		err = row.Scan(&p.ProductID, &p.WarehouseID, &p.OrderType, &p.LeadDays, &p.SafetyStock, &p.LotSizing, &p.LotQuantity)
		return p, err
	})
	if err != nil {
		return fail(err)
	}
	if input.BOMs, err = loadPlanningBOMs(ctx, tx, companyID, asOf); err != nil {
		return fail(err)
	}

	// Goods of a delivery that is confirmed or on its way have left the stock, but count as delivered only when they
	// arrive. An open production order still needs what its recipe says for all pieces, less what it was issued. A draft
	// gets the recipe that Release will give it.
	rows, err = tx.Query(ctx, `SELECT product_id,warehouse_id,due,quantity::float8,ref FROM (
			SELECT l.product_id,l.fulfillment_warehouse_id AS warehouse_id,COALESCE(o.expected_delivery_date,o.order_date) AS due,
				ROUND(l.quantity-l.quantity_delivered-COALESCE((SELECT SUM(d.quantity_to_deliver) FROM delivery_order_lines d JOIN delivery_orders h ON h.id=d.delivery_order_id WHERE d.sales_order_line_id=l.id AND h.status IN ('CONFIRMED','IN_TRANSIT')),0),4) AS quantity,o.doc_number AS ref
			FROM sales_order_lines l JOIN sales_orders o ON o.id=l.sales_order_id
			WHERE o.company_id=$1 AND o.status IN ('CONFIRMED','PROCESSING') AND l.fulfillment_warehouse_id IS NOT NULL AND l.quantity>l.quantity_delivered
			UNION ALL
			SELECT c.component_product_id,o.warehouse_id,COALESCE(o.planned_start_date,$2::date),
				ROUND(o.planned_qty*c.quantity*(1+b.scrap_pct/100)*(1+c.scrap_pct/100)-COALESCE((SELECT SUM(CASE m.movement_type WHEN 'ISSUE' THEN m.quantity ELSE -m.quantity END) FROM mrp_material_movements m WHERE m.work_order_id=o.id AND m.product_id=c.component_product_id),0),4),o.number
			FROM mrp_work_orders o JOIN mrp_boms b ON b.id=CASE WHEN o.status='DRAFT' THEN COALESCE((SELECT r.id FROM mrp_boms r WHERE r.company_id=$1 AND r.product_id=o.product_id AND r.active AND r.revision_status='APPROVED' AND r.effective_from<=GREATEST(o.planned_start_date,$2::date)
				AND (r.effective_to IS NULL OR r.effective_to>=GREATEST(o.planned_start_date,$2::date)) ORDER BY r.effective_from DESC,r.id DESC LIMIT 1),o.bom_id) ELSE o.bom_id END JOIN mrp_bom_lines c ON c.bom_id=b.id
			WHERE o.company_id=$1 AND o.status IN ('DRAFT','RELEASED','IN_PROGRESS') AND o.warehouse_id IS NOT NULL) needs
		WHERE quantity>0 ORDER BY due,ref,product_id`, companyID, asOf)
	if err != nil {
		return fail(err)
	}
	input.Demands, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (d PlanningDemand, err error) {
		err = row.Scan(&d.ProductID, &d.WarehouseID, &d.DueDate, &d.Quantity, &d.SourceRef)
		return d, err
	})
	if err != nil {
		return fail(err)
	}

	relevant := map[int64]bool{}
	for _, p := range input.Policies {
		relevant[p.ProductID] = true
	}
	for _, d := range input.Demands {
		relevant[d.ProductID] = true
	}
	for _, b := range input.BOMs {
		for _, line := range b.Lines {
			relevant[line.ComponentProductID] = true
		}
	}
	products := slices.Collect(maps.Keys(relevant))

	// Orders count as in the reorder run of purchasing (ProductsToReorder): no services, and no drafts without a price. An
	// order without a day comes when its product usually does. Requests that became an order through an award are left
	// out, as the order counts. A request has a warehouse only if planning made it.
	rows, err = tx.Query(ctx, `WITH rule AS (SELECT * FROM mrp_product_planning_policies WHERE company_id=$1 AND active),
		ordered AS (SELECT o.id,o.number,o.expected_warehouse_id,COALESCE(o.expected_date,o.created_at::date) AS due,o.expected_date IS NULL AS no_day,l.product_id,SUM(l.qty) AS qty
			FROM pos o JOIN po_lines l ON l.po_id=o.id WHERE o.company_id=$1 AND NOT o.is_service AND l.product_id=ANY($3)
				AND (o.status IN ('APPROVAL','APPROVED') OR o.status='DRAFT' AND EXISTS (SELECT 1 FROM po_lines v WHERE v.po_id=o.id AND v.price>0)) GROUP BY o.id,l.product_id),
		requested AS (SELECT r.id,r.number,l.product_id,SUM(l.qty) AS qty FROM prs r JOIN pr_lines l ON l.pr_id=r.id WHERE r.company_id=$1 AND r.status IN ('DRAFT','SUBMITTED') AND l.product_id=ANY($3)
				AND NOT EXISTS (SELECT 1 FROM rfq_lines q JOIN rfq_award_lines a ON a.rfq_line_id=q.id JOIN po_lines z ON z.rfq_award_line_id=a.id WHERE q.pr_line_id=l.id) GROUP BY r.id,l.product_id),
		supplies AS (
			SELECT s.product_id,s.warehouse_id,NULL::date AS due,s.qty,'' AS ref,FALSE AS coming FROM inventory_balances s JOIN warehouses w ON w.id=s.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1 AND s.product_id=ANY($3)
			UNION ALL
			SELECT x.product_id,x.expected_warehouse_id,x.due+CASE WHEN x.no_day THEN COALESCE((SELECT rule.lead_days FROM rule WHERE rule.product_id=x.product_id AND rule.warehouse_id=x.expected_warehouse_id),0) ELSE 0 END,
				x.qty-COALESCE((SELECT SUM(g.qty) FROM grns h JOIN grn_lines g ON g.grn_id=h.id WHERE h.po_id=x.id AND h.status='POSTED' AND g.product_id=x.product_id),0),x.number,TRUE FROM ordered x
			UNION ALL
			SELECT x.product_id,m.warehouse_id,m.due_date,x.qty,x.number,TRUE FROM requested x LEFT JOIN mrp_planning_recommendations m ON m.firmed_pr_id=x.id
			UNION ALL
			SELECT g.product_id,g.to_warehouse_id,COALESCE(g.planned_arrival_date,$2::date),SUM(g.qty),g.transfer_number,TRUE FROM v_goods_in_transit g WHERE g.company_id=$1 AND g.product_id=ANY($3) GROUP BY g.transfer_order_id,g.product_id,g.to_warehouse_id,g.planned_arrival_date,g.transfer_number
			UNION ALL
			SELECT o.product_id,o.warehouse_id,COALESCE(o.planned_due_date,GREATEST(o.planned_start_date,$2::date)),o.planned_qty-o.completed_qty,o.number,TRUE FROM mrp_work_orders o WHERE o.company_id=$1 AND o.status IN ('DRAFT','RELEASED','IN_PROGRESS') AND o.product_id=ANY($3))
		SELECT s.product_id,COALESCE(s.warehouse_id,0),s.due,ROUND(s.qty,4)::float8,s.ref,s.coming,EXISTS (SELECT 1 FROM mrp_exceptions e WHERE e.company_id=$1 AND e.resolved_action='leave_out' AND e.fingerprint='planning:'||$4||':'||s.product_id||':'||COALESCE(s.warehouse_id,0)||':'||s.ref)
		FROM supplies s WHERE ROUND(s.qty,4)>0 ORDER BY s.due NULLS FIRST,s.ref,s.product_id`, companyID, asOf, products, ReasonOverdue)
	if err != nil {
		return fail(err)
	}
	var s PlanningSupply
	var due *time.Time
	var leftOut bool
	_, err = pgx.ForEachRow(rows, []any{&s.ProductID, &s.WarehouseID, &due, &s.Quantity, &s.SourceRef, &s.Order, &leftOut}, func() error {
		s.AvailableDate = asOf
		if due != nil {
			s.AvailableDate = *due
		}
		note := PlanningIssue{PlanningKey: s.PlanningKey, DueDate: s.AvailableDate, Quantity: s.Quantity, SupplyRef: s.SourceRef, AvailableDate: s.AvailableDate}
		switch {
		case s.Order && s.WarehouseID == 0:
			note.Reason = ReasonNoWarehouse
			notes = append(notes, note)
			return nil
		case leftOut:
			return nil
		case s.Order && s.AvailableDate.Before(asOf):
			note.Reason = ReasonOverdue
			notes = append(notes, note)
			s.AvailableDate = asOf
		}
		input.Supplies = append(input.Supplies, s)
		return nil
	})
	if err != nil {
		return fail(err)
	}
	return input, notes, nil
}

// loadPlanningBOMs reads the approved recipes that hold on a day or begin after it.
func loadPlanningBOMs(ctx context.Context, tx pgx.Tx, companyID int64, asOf time.Time) ([]PlanningBOM, error) {
	rows, err := tx.Query(ctx, `SELECT b.id,b.product_id,p.sku,b.effective_from,b.effective_to,b.scrap_pct::float8,l.component_product_id,l.quantity::float8,l.scrap_pct::float8
		FROM mrp_boms b JOIN mrp_bom_lines l ON l.bom_id=b.id JOIN products p ON p.id=b.product_id
		WHERE b.company_id=$1 AND b.active AND b.revision_status='APPROVED' AND (b.effective_to IS NULL OR b.effective_to>=$2) ORDER BY b.product_id,b.effective_from DESC,b.id DESC,l.id`, companyID, asOf)
	if err != nil {
		return nil, err
	}
	var recipes []PlanningBOM
	var id, last int64
	var recipe PlanningBOM
	var line PlanningBOMLine
	var until *time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &recipe.ProductID, &recipe.SKU, &recipe.From, &until, &recipe.ScrapPct, &line.ComponentProductID, &line.Quantity, &line.ScrapPct}, func() error {
		if id != last {
			last, recipe.Until = id, time.Time{}
			if until != nil {
				recipe.Until = *until
			}
			recipes = append(recipes, recipe)
		}
		current := &recipes[len(recipes)-1]
		current.Lines = append(current.Lines, line)
		return nil
	})
	return recipes, err
}
