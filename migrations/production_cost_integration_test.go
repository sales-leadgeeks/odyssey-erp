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
	tx, run := rewind(t, "000307_decisions_on_goods", "000257_inspection_plans", name) // inspections name a step of an order by its company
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
	inspection := func(name string) int64 {
		return id(`INSERT INTO qms_inspections(company_id,name,status,created_by,updated_by) VALUES($1,$2,'IN_PROGRESS',$3,$3) RETURNING id`, company, name, user)
	}
	exec(`UPDATE mrp_subcontract_operations SET qms_inspection_id=$2 WHERE company_id=$1 AND status='INSPECTING'`, company, inspection("first"))
	exec(`INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,status,sent_quantity,received_quantity) VALUES($1,$2,$3,'CLOSED',1,2)`, company, open, supplier) // more than was sent
	orders := `SELECT STRING_AGG(MD5(to_jsonb(o)::text||COALESCE((SELECT STRING_AGG(to_jsonb(s)::text,'' ORDER BY s.id) FROM mrp_work_order_operations s WHERE s.work_order_id=o.id),'')),',' ORDER BY o.id) FROM mrp_work_orders o WHERE company_id=$1`
	before := text(orders, company)

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, before, text(orders, company), "what people have signed looks the same")
	require.Equal(t, fmt.Sprintf("1.00 1.00 true %d, 1.00 2.00 false %d", operator, user), text(`SELECT STRING_AGG(setup_minutes||' '||run_minutes||' '||finished||' '||reported_by,', ' ORDER BY id) FROM mrp_operation_reports WHERE company_id=$1`, company))
	require.Equal(t, "SENT 0, INSPECTING 5, RECEIVED 0, CLOSED 0", text(`SELECT STRING_AGG(status||' '||TRIM_SCALE(inspecting_quantity),', ' ORDER BY id) FROM mrp_subcontract_operations WHERE company_id=$1`, company))
	require.Zero(t, id(`SELECT COUNT(*) FROM mrp_work_centers WHERE company_id=$1 AND hourly_rate IS NOT NULL`, company))
	const deliveries = `SELECT STRING_AGG(o.status||' '||TRIM_SCALE(d.quantity)||' '||TRIM_SCALE(d.accepted_quantity)||' '||COALESCE(i.name,'-'),', ' ORDER BY d.id) FROM mrp_subcontract_deliveries d JOIN mrp_subcontract_operations o ON o.id=d.subcontract_id LEFT JOIN qms_inspections i ON i.id=d.qms_inspection_id WHERE d.company_id=$1`
	require.Equal(t, "SENT 2 2 -, INSPECTING 5 0 first, RECEIVED 5 5 -, CLOSED 2 2 -", text(deliveries, company))
	// A page about one order must not read the costs of all of them.
	require.Empty(t, text(`SELECT COALESCE(STRING_AGG(DISTINCT c.conrelid::regclass||'.'||a.attname,', '),'') FROM pg_constraint c JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=c.conkey[1]
		WHERE c.contype='f' AND c.conrelid::regclass::text=ANY('{mrp_work_order_costs,mrp_operation_reports,mrp_subcontract_deliveries,mrp_subcontract_outcomes,mrp_work_order_roundings,mrp_count_roundings}') AND a.attname NOT IN ('company_id','created_by','reported_by','reversed_by','received_by','decided_by')
			AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid=c.conrelid AND i.indkey[0]=c.conkey[1])`), "foreign keys without an index")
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

	// Another inspection comes with the second part of the same goods.
	exec(`UPDATE mrp_subcontract_deliveries SET quantity=3 WHERE company_id=$1 AND qms_inspection_id IS NOT NULL`, company)
	exec(`INSERT INTO mrp_subcontract_deliveries(company_id,subcontract_id,quantity,inspected,qms_inspection_id) SELECT company_id,id,2,TRUE,$2 FROM mrp_subcontract_operations WHERE company_id=$1 AND status='INSPECTING'`, company, inspection("second"))
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "inspected one by one")
	exec(`ROLLBACK TO before`)
	exec(`UPDATE mrp_subcontract_deliveries SET accepted_quantity=quantity WHERE company_id=$1 AND quantity=3`, company)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "second", text(`SELECT i.name FROM mrp_subcontract_operations o JOIN qms_inspections i ON i.id=o.qms_inspection_id WHERE o.company_id=$1`, company), "the one of the goods that are being inspected")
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
