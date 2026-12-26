//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestProductionCostBeforeAndAfter has orders of an earlier release: what was reported on the open one can be taken back,
// goods that are being inspected at a supplier's step stay so, and signatures count for the same versions.
func TestProductionCostBeforeAndAfter(t *testing.T) {
	const name = "000241_production_cost"
	tx, run := rewind(t, name)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	text := func(query string, args ...any) (s string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&s), query)
		return s
	}
	at := fmt.Sprint(time.Now().UnixNano())
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "PC"+at)
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, at+"@example.test")
	operator := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "o"+at+"@example.test")
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT $1,'x',(SELECT MIN(id) FROM categories),(SELECT MIN(id) FROM units),0,$2 RETURNING id`, "P"+at, company)
	supplier := id(`INSERT INTO suppliers(code,name) VALUES($1,'x') RETURNING id`, "S"+at)
	center := id(`INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,created_by) VALUES($1,'c','c',8,$2) RETURNING id`, company, user)
	order := func(number, status string) (first int64) {
		o := id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,status,created_by) VALUES($1,$2,$3,9,$4,$5) RETURNING id`, company, number, product, status, user)
		for i, state := range []string{"COMPLETED", "IN_PROGRESS", "READY"} {
			step := id(`INSERT INTO mrp_work_order_operations(company_id,work_order_id,work_center_id,sequence,code,name,status,actual_setup_minutes,actual_run_minutes,good_quantity,operator_id) VALUES($1,$2,$3,$4::int,$5,$5,$5,1,$4::int,$4::int,$6) RETURNING id`, company, o, center, i+1, state, map[bool]any{true: operator, false: nil}[i == 0])
			if first == 0 {
				first = step
			}
		}
		return first
	}
	open := order("open", "IN_PROGRESS")
	order("closed", "CLOSED")
	for _, status := range []string{"SENT", "INSPECTING", "RECEIVED"} {
		exec(`INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,status,sent_quantity,received_quantity) VALUES($1,$2,$3,$4,5,$5)`, company, open, supplier, status, map[bool]int{true: 2, false: 5}[status == "SENT"])
	}
	exec(`INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,status,sent_quantity,received_quantity) VALUES($1,$2,$3,'CLOSED',1,2)`, company, open, supplier) // more than was sent
	orders := `SELECT STRING_AGG(MD5(to_jsonb(o)::text||COALESCE((SELECT STRING_AGG(to_jsonb(s)::text,'' ORDER BY s.id) FROM mrp_work_order_operations s WHERE s.work_order_id=o.id),'')),',' ORDER BY o.id) FROM mrp_work_orders o WHERE company_id=$1`
	before := text(orders, company)

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, before, text(orders, company), "what people have signed looks the same")
	require.Equal(t, fmt.Sprintf("1.00 1.00 true %d, 1.00 2.00 false %d", operator, user), text(`SELECT STRING_AGG(setup_minutes||' '||run_minutes||' '||finished||' '||reported_by,', ' ORDER BY id) FROM mrp_operation_reports WHERE company_id=$1`, company))
	require.Equal(t, "SENT 0, INSPECTING 5, RECEIVED 0, CLOSED 0", text(`SELECT STRING_AGG(status||' '||TRIM_SCALE(inspecting_quantity),', ' ORDER BY id) FROM mrp_subcontract_operations WHERE company_id=$1`, company))
	require.Zero(t, id(`SELECT COUNT(*) FROM mrp_work_centers WHERE company_id=$1 AND hourly_rate IS NOT NULL`, company))
	refused := func(want, query string, args ...any) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(ctx, query, args...)
		require.ErrorContains(t, err, want, query)
		exec(`ROLLBACK TO before`)
	}
	refused("finite_numbers", `UPDATE mrp_work_centers SET hourly_rate='NaN' WHERE company_id=$1`, company)
	refused("quantities", `UPDATE mrp_subcontract_operations SET inspecting_quantity=6 WHERE company_id=$1 AND status='INSPECTING'`, company)
	exec(`UPDATE mrp_subcontract_operations SET received_at=NOW() WHERE company_id=$1 AND status<>'CLOSED'`, company)

	require.NoError(t, run(name+".down.sql"))
	refused("finite_numbers", `UPDATE mrp_work_centers SET capacity_hours_per_day='NaN' WHERE company_id=$1`, company)
	refused("finite_numbers", `UPDATE mrp_subcontract_operations SET sent_cost='NaN' WHERE company_id=$1`, company)
	require.NoError(t, run(name+".up.sql"))
	report := id(`SELECT MIN(id) FROM mrp_operation_reports WHERE company_id=$1`, company)
	exec(`INSERT INTO mrp_work_order_costs(company_id,work_order_id,operation_id,report_id,amount,created_by) SELECT company_id,work_order_id,operation_id,id,5,$2 FROM mrp_operation_reports WHERE id=$1`, report, user)
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "are part of the cost of production orders")
	exec(`ROLLBACK TO before`)
	exec(`DELETE FROM mrp_work_order_costs WHERE company_id=$1`, company)
	exec(`UPDATE mrp_subcontract_operations SET inspecting_quantity=1 WHERE company_id=$1 AND status='INSPECTING'`, company)
	require.ErrorContains(t, run(name+".down.sql"), "inspected in parts")
}
