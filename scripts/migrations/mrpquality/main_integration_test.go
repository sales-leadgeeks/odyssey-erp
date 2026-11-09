//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestCutoverRerunIsIdempotent seeds legacy MRP quality rows, runs the
// cutover twice and asserts the second run copies nothing. Everything runs
// inside one outer transaction that is rolled back, so the shared database
// keeps no rows (run's own Begin becomes a savepoint).
func TestCutoverRerunIsIdempotent(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id := func(sql string, args ...any) int64 {
		t.Helper()
		var v int64
		if err := tx.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := tx.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}

	s := fmt.Sprintf("%d", time.Now().UnixNano())
	companyID := id(`INSERT INTO companies(code,name,base_currency) VALUES($1,'MRPQ cutover','IDR') RETURNING id`, "MRPQ-"+s)
	userID := id(`INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, "mrpq-"+s+"@example.test")
	categoryID := id(`INSERT INTO categories(code,name,company_id) VALUES($1,'MRPQ cat',$2) RETURNING id`, "MRPQCAT-"+s, companyID)
	unitID := id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "MRPQU-"+s)
	productID := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'MRPQ widget',$2,$3,100,$4) RETURNING id`, "MRPQSKU-"+s, categoryID, unitID, companyID)
	woID := id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,created_by) VALUES($1,$2,$3,10,$4) RETURNING id`, companyID, "MRPQWO-"+s, productID, userID)
	planID := id(`INSERT INTO mrp_inspection_plans(company_id,product_id,name,created_by) VALUES($1,$2,'MRPQ plan',$3) RETURNING id`, companyID, productID, userID)
	id(`INSERT INTO mrp_inspections(company_id,plan_id,work_order_id,status,inspector_id) VALUES($1,$2,$3,'PENDING',$4) RETURNING id`, companyID, planID, woID, userID)
	// No inspector: created_by/updated_by fall back to the work order's creator.
	id(`INSERT INTO mrp_inspections(company_id,plan_id,work_order_id,status,created_at) VALUES($1,$2,$3,'RELEASED',now() - interval '1 hour') RETURNING id`, companyID, planID, woID)
	id(`INSERT INTO mrp_quality_holds(company_id,work_order_id,reason,status,created_by) VALUES($1,$2,'MRPQ open hold','OPEN',$3) RETURNING id`, companyID, woID, userID)
	id(`INSERT INTO mrp_quality_holds(company_id,work_order_id,reason,status,created_by,released_by,released_at) VALUES($1,$2,'MRPQ released hold','RELEASED',$3,$3,now()) RETURNING id`, companyID, woID, userID)

	totals := func() [3]int {
		return [3]int{
			count(`SELECT COUNT(*) FROM qms_inspection_plans`),
			count(`SELECT COUNT(*) FROM qms_inspections`),
			count(`SELECT COUNT(*) FROM qms_holds`),
		}
	}

	if err := run(ctx, tx); err != nil {
		t.Fatalf("first run: %v", err)
	}
	first := totals()

	if n := count(`SELECT COUNT(*) FROM qms_inspection_plans WHERE company_id=$1 AND reference_module='PRODUCT' AND reference_id=$2`, companyID, productID); n != 1 {
		t.Errorf("PRODUCT plans = %d, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM qms_inspections WHERE company_id=$1 AND reference_module='WORK_ORDER' AND reference_id=$2 AND status='PLANNED' AND created_by=$3`, companyID, woID, userID); n != 1 {
		t.Errorf("PLANNED inspections = %d, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM qms_inspections WHERE company_id=$1 AND reference_module='WORK_ORDER' AND reference_id=$2 AND status='CLOSED' AND created_by=$3 AND updated_by=$3`, companyID, woID, userID); n != 1 {
		t.Errorf("CLOSED inspections = %d, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1 AND reference_module='WORK_ORDER' AND reference_id=$2 AND status='ACTIVE' AND reason='MRPQ open hold'`, companyID, woID); n != 1 {
		t.Errorf("ACTIVE holds = %d, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1 AND reference_module='WORK_ORDER' AND reference_id=$2 AND status='RELEASED' AND reason='MRPQ released hold'`, companyID, woID); n != 1 {
		t.Errorf("RELEASED holds = %d, want 1", n)
	}

	if err := run(ctx, tx); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if second := totals(); second != first {
		t.Errorf("second run grew the QMS tables: plans/inspections/holds %v -> %v", first, second)
	}
}

// pgx.Tx must satisfy txStarter for the rollback-only test above.
var _ txStarter = pgx.Tx(nil)
