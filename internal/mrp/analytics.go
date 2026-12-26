package mrp

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ManufacturingMetrics struct {
	GoodQuantity, ScrapQuantity, WIPValue float64
	OnTimeOperations, CompletedOperations int64
}

// WorkplaceResult is what a workplace has done of a product in some days.
type WorkplaceResult struct {
	Workplace, SKU, Product     string
	Good, Scrap                 float64
	PlannedMinutes, DoneMinutes float64
	Finished, WithDate, OnTime  int64
}

type ManufacturingAnalytics struct{ pool *pgxpool.Pool }

func NewManufacturingAnalytics(pool *pgxpool.Pool) *ManufacturingAnalytics {
	return &ManufacturingAnalytics{pool: pool}
}

func (s *ManufacturingAnalytics) Metrics(ctx context.Context, companyID, workCenterID, productID int64, from, to time.Time) (ManufacturingMetrics, error) {
	var m ManufacturingMetrics
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(good_quantity),0)::float8,COALESCE(SUM(scrap_quantity),0)::float8 FROM mrp_analytics_operation_daily WHERE company_id=$1 AND ($2=0 OR work_center_id=$2) AND ($3=0 OR product_id=$3) AND ($4::date IS NULL OR day>=$4::date) AND ($5::date IS NULL OR day<=$5::date)`, companyID, workCenterID, productID, nullableTime(from), nullableTime(to)).Scan(&m.GoodQuantity, &m.ScrapQuantity)
	if err != nil {
		return m, err
	}
	if err = s.pool.QueryRow(ctx, `SELECT (COALESCE((SELECT SUM(value) FROM mrp_analytics_wip_value WHERE company_id=$1 AND ($2=0 OR product_id=$2)),0)
			+COALESCE((SELECT SUM(COALESCE((SELECT SUM(c.amount) FROM mrp_work_order_costs c WHERE c.work_order_id=o.id),0)-COALESCE((SELECT SUM(e.work_cost) FROM mrp_production_events e WHERE e.work_order_id=o.id),0)) FROM mrp_work_orders o WHERE o.company_id=$1 AND ($2=0 OR o.product_id=$2) AND o.status IN ('RELEASED','IN_PROGRESS','COMPLETED')),0))::float8`, companyID, productID).Scan(&m.WIPValue); err != nil {
		return m, err
	}
	err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FILTER(WHERE on_time),COUNT(*) FROM mrp_analytics_schedule_adherence WHERE company_id=$1 AND completed_at IS NOT NULL AND ($2=0 OR work_center_id=$2) AND ($3=0 OR product_id=$3) AND ($4::date IS NULL OR completed_at::date>=$4::date) AND ($5::date IS NULL OR completed_at::date<=$5::date)`, companyID, workCenterID, productID, nullableTime(from), nullableTime(to)).Scan(&m.OnTimeOperations, &m.CompletedOperations)
	return m, err
}

// ByWorkplace splits the finished operations of some days by workplace and product.
func (s *ManufacturingAnalytics) ByWorkplace(ctx context.Context, companyID, workCenterID, productID int64, from, to time.Time) ([]WorkplaceResult, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.name,p.sku,p.name,SUM(s.good_quantity)::float8,SUM(s.scrap_quantity)::float8,SUM(s.planned_setup_minutes+s.planned_run_minutes)::float8,SUM(s.actual_setup_minutes+s.actual_run_minutes)::float8,COUNT(*),COUNT(s.scheduled_end_at),COUNT(*) FILTER (WHERE s.completed_at<=s.scheduled_end_at)
		FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id=s.work_order_id JOIN products p ON p.id=o.product_id JOIN mrp_work_centers c ON c.id=s.work_center_id
		WHERE s.company_id=$1 AND s.status='COMPLETED' AND ($2=0 OR s.work_center_id=$2) AND ($3=0 OR o.product_id=$3) AND s.completed_at::date BETWEEN $4 AND $5 GROUP BY c.id,p.id ORDER BY c.name,p.sku LIMIT 1000`, companyID, workCenterID, productID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[WorkplaceResult])
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
