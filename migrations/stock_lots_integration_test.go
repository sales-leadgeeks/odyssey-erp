//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLotsAreReducedToTheStock: lots only grew until 000191. What they have beyond the stock is
// taken from them, first from what expires first, also if it has by now, from held lots last. The
// way back restores it.
func TestLotsAreReducedToTheStock(t *testing.T) {
	const name = "000191_stock_lots"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	company := id(`INSERT INTO companies(code,name) VALUES('LOT191','x') RETURNING id`)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'LOT191','x') RETURNING id`, company)
	warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'LOT191','x') RETURNING id`, branch)
	user := id(`INSERT INTO users(email,password_hash) VALUES('lot191@example.test','x') RETURNING id`)
	category, unit := id(`INSERT INTO categories(code,name) VALUES('LOT191','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('LOT191','x') RETURNING id`)
	product := func(sku string, stock string, lots ...string) int64 {
		t.Helper()
		p := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,$1,$2,$3,1,$4) RETURNING id`, sku, category, unit, company)
		if stock != "" {
			_, err := tx.Exec(ctx, `INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3::numeric,1)`, warehouse, p, stock)
			require.NoError(t, err)
		}
		for i, lot := range lots {
			_, err := tx.Exec(ctx, `INSERT INTO inventory_lots(product_id,warehouse_id,lot_number,qty_on_hand,expiry_date) VALUES($1,$2,$3,10,CASE $3 WHEN 'GONE' THEN CURRENT_DATE-1 WHEN 'NONE' THEN NULL ELSE CURRENT_DATE+$4::int END)`, p, warehouse, lot, i+1)
			require.NoError(t, err)
		}
		return p
	}
	many := product("L1", "13", "HELD", "FIRST", "SECOND", "NONE", "GONE")
	fits := product("L2", "12", "FIRST")
	empty := product("L3", "", "FIRST")
	below := product("L4", "-3", "FIRST")
	held := id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='HELD'`, many)
	_, err := tx.Exec(ctx, `INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,lot_id) VALUES($1,'PRODUCT',$2,'x',$3,$2,$4)`, company, many, user, held)
	require.NoError(t, err)
	shown := func(product int64, estimated string) string {
		t.Helper()
		var text string
		require.NoError(t, tx.QueryRow(ctx, `SELECT STRING_AGG(lot_number||' '||qty_on_hand::float8||`+estimated+`,', ' ORDER BY id) FROM inventory_lots WHERE product_id=$1`, product).Scan(&text))
		return text
	}
	require.NoError(t, run(name+".up.sql"))
	mark := `CASE WHEN estimated THEN '?' ELSE '' END`
	require.Equal(t, "HELD 10?, FIRST 0?, SECOND 0?, NONE 3?, GONE 0?", shown(many, mark))
	require.Equal(t, "FIRST 10", shown(fits, mark))
	require.Equal(t, "FIRST 0?", shown(empty, mark))
	require.Equal(t, "FIRST 0?", shown(below, mark))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "HELD 10, FIRST 10, SECOND 10, NONE 10, GONE 10", shown(many, `''`))
}
