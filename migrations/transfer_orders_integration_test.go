//go:build integration

package migrations

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestTransferOrdersBeforeAndAfter000235: an order that left without booking its goods can be sent again, one that has
// arrived stays, and going back stops while goods are on the way, which the release before would lose. Since 000260 goods
// can come back; they are not on the way any more.
func TestTransferOrdersBeforeAndAfter000235(t *testing.T) {
	const name, back = "000235_transfer_orders", "000260_goods_that_come_back"
	tx, run := rewind(t, back, name)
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
	exec := func(query string, args ...any) error {
		_, err := tx.Exec(t.Context(), query, args...)
		return err
	}
	company := id(`INSERT INTO companies(code,name) VALUES('TO235','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('to235@example.test','x') RETURNING id`)
	unit, kind := id(`INSERT INTO units(code,name) VALUES('TO235','x') RETURNING id`), id(`INSERT INTO categories(code,name,company_id) VALUES('TO235','x',$1) RETURNING id`, company)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('TO235','x',$1,$2,100,$3) RETURNING id`, kind, unit, company)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'TO235','x') RETURNING id`, company)
	from, to := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'TO235A','x') RETURNING id`, branch), id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'TO235B','x') RETURNING id`, branch)
	carrier := id(`INSERT INTO carriers(company_id,carrier_code,carrier_name,created_by,updated_by) VALUES($1,'TO235','x',$2,$2) RETURNING id`, company, user)
	for _, order := range []struct {
		status, notes string
		left          any
		received      any
	}{{"DRAFT", "", nil, nil}, {"DISPATCHED", "", "2026-10-02", nil}, {"IN_TRANSIT", "urgent", "2026-10-03", nil}, {"RECEIVED", "", "2026-10-01", 5}, {"CANCELLED", "", nil, nil}} {
		transfer := id(`INSERT INTO transfer_orders(company_id,transfer_number,status,from_warehouse_id,to_warehouse_id,notes,actual_dispatch_at,carrier_id,created_by) VALUES($1,$2,$2,$3,$4,NULLIF($5,''),$6::text::date,CASE WHEN $6 IS NOT NULL THEN $7::bigint END,$8) RETURNING id`, company, order.status, from, to, order.notes, order.left, carrier, user)
		require.NoError(t, exec(`INSERT INTO transfer_order_lines(company_id,transfer_order_id,product_id,quantity_requested,quantity_received) VALUES($1,$2,$3,5,$4)`, company, transfer, product, order.received))
	}
	// A role that corrects the stock and works with transfers may write off what is missing.
	role := func(name string, permissions ...string) int64 {
		role := id(`INSERT INTO roles(name) VALUES($1) RETURNING id`, name)
		require.NoError(t, exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=ANY($2)`, role, permissions))
		return role
	}
	both, stock, transfers := role("to235both", "inventory.edit", "distribution.transfers.receive"), role("to235stock", "inventory.edit"), role("to235transfers", "distribution.transfers.receive")

	orders := func() string {
		return text(`SELECT STRING_AGG(transfer_number||' '||status||COALESCE(' '||notes,'')||CASE WHEN actual_dispatch_at IS NULL THEN '' ELSE ' left' END,'; ' ORDER BY id) FROM transfer_orders WHERE company_id=$1`, company)
	}
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "DRAFT DRAFT; DISPATCHED APPROVED Dikirim 2026-10-02 tanpa membukukan stok / Dispatched 2026-10-02 without booking the stock; "+
		"IN_TRANSIT APPROVED urgent\nDikirim 2026-10-03 tanpa membukukan stok / Dispatched 2026-10-03 without booking the stock; RECEIVED RECEIVED left; CANCELLED CANCELLED", orders())
	require.Equal(t, "5 5", text(`SELECT TRIM_SCALE(quantity_shipped)||' '||TRIM_SCALE(quantity_received) FROM transfer_order_lines l JOIN transfer_orders t ON t.id=l.transfer_order_id WHERE t.company_id=$1 AND t.status='RECEIVED'`, company))
	require.Equal(t, "to235both", text(`SELECT STRING_AGG(r.name,',') FROM roles r JOIN role_permissions g ON g.role_id=r.id JOIN permissions p ON p.id=g.permission_id WHERE p.name='distribution.transfers.close' AND r.id=ANY($1)`, []int64{both, stock, transfers}))
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM v_goods_in_transit WHERE company_id=$1`, company))

	// Three of five have arrived and one is lost: one is on the way.
	require.NoError(t, exec(`UPDATE transfer_orders SET status='IN_TRANSIT' WHERE company_id=$1 AND transfer_number='DISPATCHED'`, company))
	require.NoError(t, exec(`UPDATE transfer_order_lines SET quantity_shipped=5,quantity_received=3,quantity_lost=1,unit_cost=2.5 WHERE transfer_order_id=(SELECT id FROM transfer_orders WHERE company_id=$1 AND transfer_number='DISPATCHED')`, company))
	require.Equal(t, "1 2.50", text(`SELECT TRIM_SCALE(qty)||' '||value FROM v_goods_in_transit WHERE company_id=$1`, company))
	refused := func(what string, do func() error) {
		t.Helper()
		require.NoError(t, exec(`SAVEPOINT try`))
		require.ErrorContains(t, do(), what)
		require.NoError(t, exec(`ROLLBACK TO SAVEPOINT try`))
	}
	refused("transfer_lines_never_more", func() error {
		return exec(`UPDATE transfer_order_lines SET quantity_received=5 WHERE company_id=$1 AND quantity_lost=1`, company)
	})
	refused("transfer_transport_assignment", func() error {
		return exec(`UPDATE transfer_orders SET vehicle_id=1 WHERE company_id=$1`, company)
	})
	refused("goods of transfer orders are on the way", func() error { return run(name + ".down.sql") })
	require.NoError(t, run(back+".up.sql"))
	require.Equal(t, "1 2.50", text(`SELECT TRIM_SCALE(qty)||' '||value FROM v_goods_in_transit WHERE company_id=$1`, company))
	refused("transfer_lines_never_more", func() error {
		return exec(`UPDATE transfer_order_lines SET quantity_back=2 WHERE company_id=$1 AND quantity_lost=1`, company)
	})
	require.NoError(t, exec(`UPDATE transfer_order_lines SET quantity_back=1 WHERE company_id=$1 AND quantity_lost=1`, company))
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM v_goods_in_transit WHERE company_id=$1`, company))
	refused("have come back", func() error { return run(back + ".down.sql") })
	require.NoError(t, exec(`UPDATE transfer_order_lines SET quantity_back=NULL WHERE company_id=$1`, company))
	require.NoError(t, run(back+".down.sql"))
	require.Equal(t, "1 2.50", text(`SELECT TRIM_SCALE(qty)||' '||value FROM v_goods_in_transit WHERE company_id=$1`, company))

	require.NoError(t, exec(`UPDATE transfer_orders SET status='RECEIVED' WHERE company_id=$1 AND status='IN_TRANSIT'`, company))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM permissions WHERE name='distribution.transfers.close'`))
	require.NoError(t, run(name+".up.sql"))
}
