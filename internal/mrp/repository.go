package mrp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type SQLRepository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *SQLRepository { return &SQLRepository{pool: pool} }

func (r *SQLRepository) CreateBOM(ctx context.Context, b BOM) (BOM, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return BOM{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var out BOM
	err = tx.QueryRow(ctx, `INSERT INTO mrp_boms(company_id,product_id,version,effective_from,scrap_pct,active,revision_status,change_reason,created_by) SELECT $1,p.id,$3,$4,$5,$6,'DRAFT',$7,$8 FROM products p WHERE p.id=$2 AND COALESCE(p.company_id,$1)=$1 RETURNING id,company_id,product_id,version,effective_from::timestamptz,scrap_pct::float8,active,revision_status,COALESCE(change_reason,'')`, b.CompanyID, b.ProductID, b.Version, b.EffectiveFrom, b.ScrapPct, b.Active, nullIfBlank(b.ChangeReason), b.CreatedBy).Scan(&out.ID, &out.CompanyID, &out.ProductID, &out.Version, &out.EffectiveFrom, &out.ScrapPct, &out.Active, &out.RevisionStatus, &out.ChangeReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return BOM{}, ErrNotFound
	}
	if err != nil {
		return BOM{}, err
	}
	if err := insertLines(ctx, tx, out, b.Lines); err != nil {
		return BOM{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return BOM{}, err
	}
	out.Lines = b.Lines
	return out, nil
}

func insertLines(ctx context.Context, tx pgx.Tx, bom BOM, lines []BOMLine) error {
	for _, line := range lines {
		result, err := tx.Exec(ctx, `INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity,scrap_pct) SELECT $1,p.id,$3,$4 FROM products p WHERE p.id=$2 AND COALESCE(p.company_id,$5)=$5`, bom.ID, line.ProductID, line.Quantity, line.ScrapPct, bom.CompanyID)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return ErrNotFound
		}
	}
	return nil
}

func (r *SQLRepository) CreateBOMRevision(ctx context.Context, companyID, sourceBOMID, actorID int64, in BOMRevisionInput) (BOM, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return BOM{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var out BOM
	err = tx.QueryRow(ctx, `INSERT INTO mrp_boms(company_id,product_id,version,effective_from,scrap_pct,active,revision_status,change_reason,created_by)
		SELECT company_id,product_id,$4,$5,COALESCE($7::numeric,scrap_pct),TRUE,'DRAFT',$6,$3 FROM mrp_boms WHERE id=$2 AND company_id=$1
		RETURNING id,company_id,product_id,version,effective_from::timestamptz,scrap_pct::float8,active,revision_status,change_reason`, companyID, sourceBOMID, actorID, in.Version, planningDay(in.EffectiveFrom), in.ChangeReason, in.ScrapPct).Scan(&out.ID, &out.CompanyID, &out.ProductID, &out.Version, &out.EffectiveFrom, &out.ScrapPct, &out.Active, &out.RevisionStatus, &out.ChangeReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return BOM{}, ErrNotFound
	}
	if err != nil {
		return BOM{}, err
	}
	if len(in.Lines) > 0 {
		if err := checkLines(out.ProductID, out.ScrapPct, in.Lines); err != nil {
			return BOM{}, err
		}
		if err := insertLines(ctx, tx, out, in.Lines); err != nil {
			return BOM{}, err
		}
		out.Lines = in.Lines
		return out, tx.Commit(ctx)
	}
	rows, err := tx.Query(ctx, `INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity,scrap_pct) SELECT $1,component_product_id,quantity,scrap_pct FROM mrp_bom_lines WHERE bom_id=$2 RETURNING component_product_id,quantity::float8,scrap_pct::float8`, out.ID, sourceBOMID)
	if err != nil {
		return BOM{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var line BOMLine
		if err := rows.Scan(&line.ProductID, &line.Quantity, &line.ScrapPct); err != nil {
			return BOM{}, err
		}
		out.Lines = append(out.Lines, line)
	}
	if err := rows.Err(); err != nil {
		return BOM{}, err
	}
	if len(out.Lines) == 0 {
		return BOM{}, ErrInvalidState
	}
	if err := tx.Commit(ctx); err != nil {
		return BOM{}, err
	}
	return out, nil
}

// ApproveBOM puts a revision in force from its first day on. The present one ends the day before; until then it stays in
// force. One that begins on or after that day and has begun already is replaced. A later one that is approved stays, and
// the new one ends the day before it.
func (r *SQLRepository) ApproveBOM(ctx context.Context, companyID, bomID, actorID int64, reason string) (BOM, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return BOM{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var productID int64
	err = tx.QueryRow(ctx, `SELECT product_id FROM mrp_boms WHERE company_id=$1 AND id=$2`, companyID, bomID).Scan(&productID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BOM{}, ErrNotFound
	}
	if err != nil {
		return BOM{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT id FROM mrp_boms WHERE company_id=$1 AND product_id=$2 ORDER BY id FOR UPDATE`, companyID, productID); err != nil {
		return BOM{}, err
	}
	var from time.Time
	var status string
	if err = tx.QueryRow(ctx, `SELECT effective_from,revision_status FROM mrp_boms WHERE id=$1`, bomID).Scan(&from, &status); err != nil {
		return BOM{}, err
	}
	if status != BOMRevisionDraft {
		return BOM{}, refuse("Hanya draf yang dapat disetujui / Only a draft can be approved")
	}
	today := shared.BusinessToday()
	if _, err = tx.Exec(ctx, `UPDATE mrp_boms SET effective_to=LEAST(effective_to,GREATEST(effective_from,$3::date-1)),revision_status=CASE WHEN effective_from>=$3 OR $3<=$4 THEN 'SUPERSEDED' ELSE revision_status END,active=active AND NOT (effective_from>=$3 OR $3<=$4)
			WHERE company_id=$1 AND product_id=$2 AND revision_status='APPROVED' AND (effective_from<=$3 OR effective_from<=$4)`, companyID, productID, from, today); err != nil {
		return BOM{}, err
	}
	var out BOM
	err = tx.QueryRow(ctx, `UPDATE mrp_boms SET revision_status='APPROVED',approved_by=$3,approved_at=NOW(),change_reason=$4,active=TRUE,effective_to=(SELECT MIN(later.effective_from)-1 FROM mrp_boms later WHERE later.company_id=$1 AND later.product_id=mrp_boms.product_id AND later.revision_status='APPROVED' AND later.effective_from>$5)
		WHERE company_id=$1 AND id=$2 RETURNING id,company_id,product_id,version,effective_from::timestamptz,COALESCE(effective_to::timestamptz,'0001-01-01'::timestamptz),scrap_pct::float8,active,revision_status,approved_by,approved_at,change_reason`, companyID, bomID, actorID, strings.TrimSpace(reason), from).Scan(&out.ID, &out.CompanyID, &out.ProductID, &out.Version, &out.EffectiveFrom, &out.EffectiveTo, &out.ScrapPct, &out.Active, &out.RevisionStatus, &out.ApprovedBy, &out.ApprovedAt, &out.ChangeReason)
	if err != nil {
		return BOM{}, err
	}
	if out.EffectiveTo.Year() == 1 {
		out.EffectiveTo = out.EffectiveTo.UTC()
	}
	if err := tx.Commit(ctx); err != nil {
		return BOM{}, err
	}
	return out, nil
}

func (r *SQLRepository) ListBOMRevisions(ctx context.Context, companyID, productID int64) ([]BOM, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,company_id,product_id,version,effective_from::timestamptz,COALESCE(effective_to::timestamptz,'0001-01-01'::timestamptz),scrap_pct::float8,active,revision_status,approved_by,approved_at,COALESCE(change_reason,'') FROM mrp_boms WHERE company_id=$1 AND product_id=$2 ORDER BY effective_from DESC,id DESC`, companyID, productID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BOM
	for rows.Next() {
		var b BOM
		if err := rows.Scan(&b.ID, &b.CompanyID, &b.ProductID, &b.Version, &b.EffectiveFrom, &b.EffectiveTo, &b.ScrapPct, &b.Active, &b.RevisionStatus, &b.ApprovedBy, &b.ApprovedAt, &b.ChangeReason); err != nil {
			return nil, err
		}
		if b.EffectiveTo.Year() == 1 {
			b.EffectiveTo = b.EffectiveTo.UTC()
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (r *SQLRepository) CreateWorkOrder(ctx context.Context, o WorkOrder, starts time.Time) (WorkOrder, error) {
	var known bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM products WHERE id=$2 AND COALESCE(company_id,$1)=$1) AND EXISTS (SELECT 1 FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$3 AND b.company_id=$1)`, o.CompanyID, o.ProductID, o.WarehouseID).Scan(&known); err != nil {
		return WorkOrder{}, err
	}
	if !known {
		return WorkOrder{}, ErrNotFound
	}
	var out WorkOrder
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		number, err := shared.NextDocumentNumber(ctx, tx, shared.ProductionOrderNumbers, o.CompanyID, shared.BusinessToday())
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,status,created_by,planned_start_date,planned_due_date)
			SELECT b.company_id,$10,b.product_id,b.id,$4,$5,'DRAFT',$6,$8,$9 FROM mrp_boms b
			WHERE b.company_id=$1 AND b.product_id=$2 AND ($3::bigint=0 OR b.id=$3) AND b.active AND b.revision_status='APPROVED' AND b.effective_from<=$7 AND (b.effective_to IS NULL OR b.effective_to>=$7) ORDER BY b.effective_from DESC,b.id DESC LIMIT 1
			RETURNING id,company_id,number,product_id,bom_id,warehouse_id,planned_qty::float8,completed_qty::float8,status,created_by,planned_start_date,planned_due_date`,
			o.CompanyID, o.ProductID, o.BOMID, o.WarehouseID, o.PlannedQty, o.CreatedBy, starts, o.PlannedStart, o.PlannedDue, number).Scan(&out.ID, &out.CompanyID, &out.Number, &out.ProductID, &out.BOMID, &out.WarehouseID, &out.PlannedQty, &out.CompletedQty, &out.Status, &out.CreatedBy, &out.PlannedStart, &out.PlannedDue)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoRecipe
		}
		return err
	})
	return out, err
}

func (r *SQLRepository) GetBOM(ctx context.Context, companyID, bomID int64) (BOM, error) {
	var b BOM
	err := r.pool.QueryRow(ctx, `SELECT id,company_id,product_id,version,effective_from::timestamptz,COALESCE(effective_to::timestamptz,'0001-01-01'::timestamptz),active,scrap_pct::float8,revision_status,approved_by,approved_at,COALESCE(change_reason,'') FROM mrp_boms WHERE company_id=$1 AND id=$2`, companyID, bomID).Scan(&b.ID, &b.CompanyID, &b.ProductID, &b.Version, &b.EffectiveFrom, &b.EffectiveTo, &b.Active, &b.ScrapPct, &b.RevisionStatus, &b.ApprovedBy, &b.ApprovedAt, &b.ChangeReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return BOM{}, ErrNotFound
	}
	if err != nil {
		return BOM{}, err
	}
	if b.EffectiveTo.Year() == 1 {
		b.EffectiveTo = b.EffectiveTo.UTC()
	}
	rows, err := r.pool.Query(ctx, `SELECT component_product_id,quantity,scrap_pct FROM mrp_bom_lines WHERE bom_id=$1 ORDER BY id`, bomID)
	if err != nil {
		return BOM{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var l BOMLine
		if err := rows.Scan(&l.ProductID, &l.Quantity, &l.ScrapPct); err != nil {
			return BOM{}, err
		}
		b.Lines = append(b.Lines, l)
	}
	return b, rows.Err()
}
func (r *SQLRepository) CreateWIPLocation(ctx context.Context, location WIPLocation) (WIPLocation, error) {
	var out WIPLocation
	fields := []any{&out.ID, &out.CompanyID, &out.WarehouseID, &out.WIPWarehouseID, &out.WorkCenterID, &out.Name, &out.Active, &out.CreatedBy}
	name := strings.TrimSpace(location.Name)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// One that is not used any more still holds the place of its warehouse and workplace. It is used again.
		err := tx.QueryRow(ctx, `UPDATE mrp_wip_locations l SET wip_warehouse_id=wip.id,name=$5,active=TRUE,created_by=$6 FROM warehouses wip JOIN branches wb ON wb.id=wip.branch_id AND wb.company_id=$1
			WHERE wip.id=$3 AND l.company_id=$1 AND l.warehouse_id=$2 AND l.work_center_id IS NOT DISTINCT FROM $4::bigint AND NOT l.active
			RETURNING l.id,l.company_id,l.warehouse_id,l.wip_warehouse_id,l.work_center_id,l.name,l.active,l.created_by`, location.CompanyID, location.WarehouseID, location.WIPWarehouseID, location.WorkCenterID, name, location.CreatedBy).Scan(fields...)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO mrp_wip_locations(company_id,warehouse_id,wip_warehouse_id,work_center_id,name,active,created_by)
			SELECT $1,source.id,wip.id,$4,$5,TRUE,$6 FROM warehouses source JOIN branches sb ON sb.id=source.branch_id AND sb.company_id=$1 JOIN warehouses wip ON wip.id=$3 JOIN branches wb ON wb.id=wip.branch_id AND wb.company_id=$1 WHERE source.id=$2
			RETURNING id,company_id,warehouse_id,wip_warehouse_id,work_center_id,name,active,created_by`, location.CompanyID, location.WarehouseID, location.WIPWarehouseID, location.WorkCenterID, name, location.CreatedBy).Scan(fields...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return WIPLocation{}, ErrNotFound
	}
	return out, err
}
func (r *SQLRepository) ListWIPLocations(ctx context.Context, companyID int64) ([]WIPLocation, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,company_id,warehouse_id,wip_warehouse_id,work_center_id,name,active,created_by FROM mrp_wip_locations WHERE company_id=$1 ORDER BY warehouse_id,work_center_id NULLS FIRST,id`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WIPLocation
	for rows.Next() {
		var location WIPLocation
		if err := rows.Scan(&location.ID, &location.CompanyID, &location.WarehouseID, &location.WIPWarehouseID, &location.WorkCenterID, &location.Name, &location.Active, &location.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, location)
	}
	return out, rows.Err()
}
func (r *SQLRepository) DeactivateWIPLocation(ctx context.Context, companyID, id int64) error {
	result, err := r.pool.Exec(ctx, `UPDATE mrp_wip_locations SET active=FALSE WHERE company_id=$1 AND id=$2 AND active`, companyID, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
func (r *SQLRepository) CreateWorkCenter(ctx context.Context, center WorkCenter) (WorkCenter, error) {
	var out WorkCenter
	err := r.pool.QueryRow(ctx, `INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,active,created_by) VALUES($1,$2,$3,$4,$5,$6) RETURNING id,company_id,code,name,capacity_hours_per_day::float8,active,created_by`, center.CompanyID, center.Code, center.Name, center.CapacityHoursPerDay, center.Active, center.CreatedBy).Scan(&out.ID, &out.CompanyID, &out.Code, &out.Name, &out.CapacityHoursPerDay, &out.Active, &out.CreatedBy)
	return out, err
}

func (r *SQLRepository) CreateRouting(ctx context.Context, routing Routing) (Routing, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Routing{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var out Routing
	err = tx.QueryRow(ctx, `INSERT INTO mrp_routings(company_id,product_id,code,version,active,created_by) SELECT $1,p.id,$3,$4,$5,$6 FROM products p WHERE p.id=$2 AND COALESCE(p.company_id,$1)=$1 RETURNING id,company_id,product_id,code,version,active,created_by`, routing.CompanyID, routing.ProductID, routing.Code, routing.Version, routing.Active, routing.CreatedBy).Scan(&out.ID, &out.CompanyID, &out.ProductID, &out.Code, &out.Version, &out.Active, &out.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Routing{}, ErrNotFound
	}
	if err != nil {
		return Routing{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mrp_routings SET active=FALSE,updated_at=NOW() WHERE company_id=$1 AND product_id=$2 AND id<>$3 AND active`, out.CompanyID, out.ProductID, out.ID); err != nil {
		return Routing{}, err
	}
	for _, operation := range routing.Operations {
		var outOperation RoutingOperation
		err = tx.QueryRow(ctx, `INSERT INTO mrp_routing_operations(routing_id,work_center_id,sequence,code,name,setup_minutes,run_minutes,yield_pct,per_piece) SELECT $1,wc.id,$3,$4,$5,$6,$7,$8,$10 FROM mrp_work_centers wc JOIN mrp_routings r ON r.id=$1 AND r.company_id=$9 WHERE wc.id=$2 AND wc.company_id=$9 AND wc.active RETURNING id,routing_id,work_center_id,sequence,code,name,setup_minutes::float8,run_minutes::float8,yield_pct::float8,per_piece`, out.ID, operation.WorkCenterID, operation.Sequence, strings.TrimSpace(operation.Code), strings.TrimSpace(operation.Name), operation.SetupMinutes, operation.RunMinutes, operation.YieldPct, routing.CompanyID, operation.PerPiece).Scan(&outOperation.ID, &outOperation.RoutingID, &outOperation.WorkCenterID, &outOperation.Sequence, &outOperation.Code, &outOperation.Name, &outOperation.SetupMinutes, &outOperation.RunMinutes, &outOperation.YieldPct, &outOperation.PerPiece)
		if errors.Is(err, pgx.ErrNoRows) {
			return Routing{}, refuse("Tempat kerja ini tidak dipakai lagi atau tidak ada / This workplace is not in use or does not exist")
		}
		if err != nil {
			return Routing{}, err
		}
		out.Operations = append(out.Operations, outOperation)
	}
	if err := tx.Commit(ctx); err != nil {
		return Routing{}, err
	}
	return out, nil
}

var _ Repository = (*SQLRepository)(nil)

func nullIfBlank(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.TrimSpace(value)
}
