//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestProductionBeforeAndAfter000205 has an order that an earlier release has begun: its steps are ten apart and one was
// split, and it has used material.
func TestProductionBeforeAndAfter000205(t *testing.T) {
	const name = "000205_mrp_production"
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
	refused := func(want, query string, args ...any) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(ctx, query, args...)
		require.ErrorContains(t, err, want, query)
		exec(`ROLLBACK TO before`)
	}
	at := fmt.Sprint(time.Now().UnixNano())
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "MP"+at)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'B','x') RETURNING id`, company)
	store, wip := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'S') RETURNING id`, branch, "S"+at), id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,'W') RETURNING id`, branch, "W"+at)
	user, author := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, at+"@example.test"), id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "a"+at+"@example.test")
	category, unit := id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "C"+at), id(`INSERT INTO units(code,name) VALUES($1,'x') RETURNING id`, "U"+at)
	product := func(sku string) int64 {
		return id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'x',$2,$3,0,$4) RETURNING id`, sku+at, category, unit, company)
	}
	made, first, second := product("M"), product("F"), product("S")
	bom := id(`INSERT INTO mrp_boms(company_id,product_id,version,effective_from,created_by) VALUES($1,$2,'1','2026-01-01',$3) RETURNING id`, company, made, author)
	exec(`INSERT INTO mrp_bom_lines(bom_id,component_product_id,quantity) VALUES($1,$2,1)`, bom, first)
	exec(`UPDATE mrp_boms SET revision_status='APPROVED',approved_by=$2,approved_at=NOW() WHERE id=$1`, bom, user)
	center := id(`INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,created_by) VALUES($1,'c','c',8,$2) RETURNING id`, company, user)
	routing := id(`INSERT INTO mrp_routings(company_id,product_id,code,version,created_by) VALUES($1,$2,'r','1',$3) RETURNING id`, company, made, user)
	exec(`INSERT INTO mrp_routing_operations(routing_id,work_center_id,sequence,code,name,run_minutes) VALUES($1,$2,10,'a','a',60)`, routing, center)
	order := func(status string) int64 {
		o := id(`INSERT INTO mrp_work_orders(company_id,number,product_id,bom_id,warehouse_id,planned_qty,status,created_by) VALUES($1,$2,$3,$4,$5,9,$6,$7) RETURNING id`, company, status, made, bom, store, status, user)
		for i, code := range []string{"A", "A-SPLIT", "B", "C"} {
			exec(`INSERT INTO mrp_work_order_operations(company_id,work_order_id,work_center_id,sequence,code,name) VALUES($1,$2,$3,$4,$5,$5)`, company, o, center, []int{10, 11, 20, 30}[i], code)
		}
		return o
	}
	open, done := order("IN_PROGRESS"), order("COMPLETED")
	exec(`INSERT INTO mrp_operation_dependencies SELECT c.id,b.id FROM mrp_work_order_operations b JOIN mrp_work_order_operations c ON c.work_order_id=b.work_order_id AND c.code='C' WHERE b.work_order_id=$1 AND b.code='B'`, open) // as if they were 2 and 3
	event := id(`INSERT INTO mrp_production_events(company_id,work_order_id,event_type,idempotency_key,quantity,created_by) VALUES($1,$2,'COMPLETE','k',1,$3) RETURNING id`, company, open, user)
	exec(`INSERT INTO inventory_tx(code,tx_type,warehouse_id,posted_at) VALUES($1,'ADJUST',$2,NOW())`, fmt.Sprintf("MRP-WIP-CONSUME-%d-%d-%d", open, event, first), wip)
	for _, component := range []int64{first, second} { // nobody knows any more where the second one came from
		exec(`INSERT INTO mrp_production_receipt_costs(company_id,production_event_id,component_product_id,quantity,unit_cost,extended_amount) VALUES($1,$2,$3,2,3,6)`, company, event, component)
	}

	require.NoError(t, run(name+".up.sql"))
	links := `SELECT COALESCE(STRING_AGG(b.code||'>'||a.code,' ' ORDER BY a.sequence,b.sequence),'') FROM mrp_operation_dependencies d JOIN mrp_work_order_operations a ON a.id=d.operation_id JOIN mrp_work_order_operations b ON b.id=d.predecessor_operation_id WHERE a.work_order_id=$1`
	require.Equal(t, "A>B A-SPLIT>B B>C", text(links, open))
	require.Empty(t, text(links, done), "a finished order needs none")
	require.Equal(t, fmt.Sprintf("%d,?", wip), text(`SELECT STRING_AGG(COALESCE(wip_warehouse_id::text,'?'),',' ORDER BY id) FROM mrp_production_receipt_costs WHERE production_event_id=$1`, event))
	require.Equal(t, "false", text(`SELECT per_piece::text FROM mrp_routing_operations WHERE routing_id=$1`, routing), "minutes keep their meaning")

	// The end of a recipe may come closer, and its author may leave; nothing else changes.
	exec(`UPDATE mrp_boms SET effective_to='2026-06-30' WHERE id=$1`, bom)
	refused("immutable", `UPDATE mrp_boms SET effective_to='2026-07-01' WHERE id=$1`, bom)
	refused("immutable", `UPDATE mrp_boms SET effective_to='2026-05-01',scrap_pct=1 WHERE id=$1`, bom)
	refused("immutable", `UPDATE mrp_boms SET active=FALSE WHERE id=$1`, bom)
	exec(`DELETE FROM users WHERE id=$1`, author)
	exec(`UPDATE mrp_boms SET revision_status='SUPERSEDED',active=FALSE,effective_to=LEAST(COALESCE(effective_to,'2026-03-01'),'2026-03-01') WHERE id=$1`, bom) // as the release before does
	refused("immutable", `UPDATE mrp_boms SET revision_status='DRAFT' WHERE id=$1`, bom)
	refused("immutable", `DELETE FROM mrp_bom_lines WHERE bom_id=$1`, bom)
	exec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type) VALUES($1,'BOM')`, company)
	require.Equal(t, "{}", text(`SELECT approver_roles::text FROM mrp_controlled_record_policies WHERE company_id=$1`, company))

	// The way back adds up what was used in parts, and refuses what it cannot hold.
	exec(`INSERT INTO mrp_production_receipt_costs(company_id,production_event_id,component_product_id,quantity,unit_cost,extended_amount,part) VALUES($1,$2,$3,1,9,9,2)`, company, event, first)
	exec(`INSERT INTO mrp_material_movements(company_id,work_order_id,product_id,source_warehouse_id,destination_warehouse_id,quantity,movement_type,idempotency_key,created_by) VALUES($1,$2,$3,$4,$4,1,'SCRAP','s',$5)`, company, open, first, wip, user)
	exec(`SAVEPOINT back`)
	require.ErrorContains(t, run(name+".down.sql"), "orders have used up material")
	exec(`ROLLBACK TO back`)
	exec(`DELETE FROM mrp_material_movements WHERE work_order_id=$1`, open)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "3@5=15,2@3=6", text(`SELECT STRING_AGG(TRIM_SCALE(quantity)||'@'||TRIM_SCALE(unit_cost)||'='||TRIM_SCALE(extended_amount),',' ORDER BY id) FROM mrp_production_receipt_costs WHERE production_event_id=$1`, event))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "A>B A-SPLIT>B B>C", text(links, open), "links that are there stay as they are")
}
