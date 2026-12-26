//go:build integration

package migrations

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestLoadsBeforeAndAfter000261: loads of the release before keep what they are, and those that it sent and never finished
// are told apart. Going back stops while documents are on open loads.
func TestLoadsBeforeAndAfter000261(t *testing.T) {
	const name = "000261_loads_and_their_documents"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, append([]any{pgx.QueryExecModeExec}, args...)...).Scan(&out), query)
		return out
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err)
	}
	company := id(`INSERT INTO companies(code,name) VALUES('LD261','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('ld261@example.test','x') RETURNING id`)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'LD261','x') RETURNING id`, company)
	from, to := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'LD261A','x') RETURNING id`, branch), id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'LD261B','x') RETURNING id`, branch)
	for _, status := range []string{"DRAFT", "PLANNED", "READY", "DISPATCHED", "IN_TRANSIT", "DELIVERED", "CANCELLED"} {
		exec(`INSERT INTO loads(company_id,load_number,status,origin_warehouse_id,created_by) VALUES($1,$2,$2,$3,$4)`, company, status, from, user)
	}
	exec(`INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,is_active,created_by) VALUES($1,$2,'old','WEIGHT',NULL,$3)`, company, from, user)

	require.NoError(t, run(name+".up.sql"))
	states := func() string {
		return text(`SELECT STRING_AGG(l.load_number||' '||v.state,', ' ORDER BY l.id) FROM loads l JOIN v_loads v ON v.id=l.id WHERE l.company_id=$1`, company)
	}
	require.Equal(t, "DRAFT PLANNED, PLANNED PLANNED, READY PLANNED, DISPATCHED DISPATCHED, IN_TRANSIT DISPATCHED, DELIVERED DELIVERED, CANCELLED CANCELLED", states())
	require.Equal(t, "true BLOCK", text(`SELECT is_active||' '||effect FROM planning_rules WHERE company_id=$1`, company))

	// A load follows what is on it.
	order := id(`INSERT INTO transfer_orders(company_id,transfer_number,status,from_warehouse_id,to_warehouse_id,created_by) VALUES($1,'T','APPROVED',$2,$3,$4) RETURNING id`, company, from, to, user)
	exec(`INSERT INTO load_documents(company_id,load_id,transfer_order_id,stop) SELECT company_id,id,$2,1 FROM loads WHERE company_id=$1 AND load_number='IN_TRANSIT'`, company, order)
	state := func(status string) string {
		exec(`UPDATE transfer_orders SET status=$2,actual_dispatch_at=NOW() WHERE id=$1`, order, status)
		return text(`SELECT v.state||' '||d.state FROM v_load_documents d JOIN v_loads v ON v.id=d.load_id WHERE d.company_id=$1`, company)
	}
	require.Equal(t, "IN_TRANSIT IN_TRANSIT", state("IN_TRANSIT"))
	exec(`SAVEPOINT try`)
	require.ErrorContains(t, run(name+".down.sql"), "loads carry documents")
	exec(`ROLLBACK TO SAVEPOINT try`)
	require.Equal(t, "CANCELLED BACK", state("CANCELLED"))
	require.Equal(t, "DELIVERED ARRIVED", state("RECEIVED"))

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "DELIVERED", text(`SELECT status FROM loads WHERE company_id=$1 AND load_number='IN_TRANSIT'`, company))
	require.Equal(t, "READY", text(`SELECT status FROM loads WHERE company_id=$1 AND load_number='READY'`, company))
	require.NoError(t, run(name+".up.sql"))
}
