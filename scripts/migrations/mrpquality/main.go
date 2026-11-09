// Command mrpquality is the one-off cutover that copies the legacy MRP quality
// tables (mrp_inspection_plans, mrp_inspections, mrp_quality_holds) into the
// QMS tables. It maps the MRP vocabulary onto the QMS one:
//
//   - holds: status OPEN -> ACTIVE, anything else -> RELEASED; module WORK_ORDER
//   - inspections: status PENDING -> PLANNED, RELEASED -> CLOSED, others kept;
//     module WORK_ORDER
//   - inspection plans: module PRODUCT (was MRP_PRODUCT), reference = product
//
// Operation-level hold semantics (mrp_quality_holds.operation_id) are dropped:
// a WORK_ORDER hold blocks the whole work order.
//
// Every INSERT ... SELECT skips rows already copied (NOT EXISTS), so a rerun
// copies nothing twice. All steps run in one transaction; any error rolls it
// back and exits 1.
//
// Usage: PG_DSN=postgres://... go run ./scripts/migrations/mrpquality
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// copyInspectionPlansSQL copies MRP inspection plans as PRODUCT plans. Rerun
// key: (company, module, reference_id = product_id).
const copyInspectionPlansSQL = `
INSERT INTO qms_inspection_plans (company_id, name, description, reference_module, reference_id, is_active, created_by, created_at)
SELECT src.company_id, LEFT(src.name, 100), 'Migrated from MRP', 'PRODUCT', src.product_id, src.active, src.created_by, src.created_at
FROM mrp_inspection_plans src
WHERE NOT EXISTS (
    SELECT 1 FROM qms_inspection_plans q
    WHERE q.company_id = src.company_id
      AND q.reference_module = 'PRODUCT'
      AND q.reference_id = src.product_id
)`

// copyInspectionsSQL copies MRP inspections as WORK_ORDER inspections, mapping
// the statuses onto the 000143 CHECK. mrp_inspections has no creator, so the
// inspector, then the approver, then the work order's creator stands in.
const copyInspectionsSQL = `
INSERT INTO qms_inspections (company_id, name, description, reference_module, reference_id, status, inspector_id, created_by, updated_by, created_at)
SELECT src.company_id, 'MRP Inspection ' || src.id, 'Migrated MRP inspection', 'WORK_ORDER', src.work_order_id,
       CASE src.status WHEN 'PENDING' THEN 'PLANNED' WHEN 'RELEASED' THEN 'CLOSED' ELSE src.status END,
       src.inspector_id,
       COALESCE(src.inspector_id, src.approved_by, wo.created_by),
       COALESCE(src.inspector_id, src.approved_by, wo.created_by),
       src.created_at
FROM mrp_inspections src
JOIN mrp_work_orders wo ON wo.id = src.work_order_id
WHERE NOT EXISTS (
    SELECT 1 FROM qms_inspections q
    WHERE q.company_id = src.company_id
      AND q.reference_module = 'WORK_ORDER'
      AND q.reference_id = src.work_order_id
      AND q.created_at = src.created_at
)`

// copyHoldsSQL copies MRP quality holds as WORK_ORDER holds (OPEN -> ACTIVE,
// anything else -> RELEASED).
const copyHoldsSQL = `
INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, status, created_by, created_at, released_by, released_at)
SELECT src.company_id, 'WORK_ORDER', src.work_order_id, src.reason,
       CASE WHEN src.status = 'OPEN' THEN 'ACTIVE' ELSE 'RELEASED' END,
       src.created_by, src.created_at, src.released_by, src.released_at
FROM mrp_quality_holds src
WHERE NOT EXISTS (
    SELECT 1 FROM qms_holds q
    WHERE q.company_id = src.company_id
      AND q.reference_module = 'WORK_ORDER'
      AND q.reference_id = src.work_order_id
      AND q.created_at = src.created_at
      AND q.reason = src.reason
)`

// steps run in order inside one transaction.
var steps = []struct {
	name string
	sql  string
}{
	{"inspection plans", copyInspectionPlansSQL},
	{"inspections", copyInspectionsSQL},
	{"holds", copyHoldsSQL},
}

// txStarter is satisfied by *pgxpool.Pool and by pgx.Tx (a nested Begin is a
// savepoint, which lets the integration test roll everything back).
type txStarter interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// run copies every step in one transaction. On error the transaction is
// rolled back before run returns.
func run(ctx context.Context, pool txStarter) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	for _, step := range steps {
		tag, err := tx.Exec(ctx, step.sql)
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate %s: %w", step.name, err)
		}
		log.Printf("migrated %s: %d rows", step.name, tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func main() {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		dsn = "postgres://odyssey:odyssey@localhost:5432/odyssey?sslmode=disable"
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("connect to database: %v", err)
	}

	// run rolls its transaction back explicitly before returning an error, so
	// nothing is left open when log.Fatalf exits without running defers.
	if err := run(ctx, pool); err != nil {
		pool.Close()
		log.Fatalf("MRP quality cutover failed, nothing committed: %v", err)
	}
	pool.Close()
	log.Println("MRP quality cutover completed")
}
