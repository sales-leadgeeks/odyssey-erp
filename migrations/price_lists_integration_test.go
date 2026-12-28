//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPricesBeforeAndAfter000301And000302: who writes orders may type prices as before, lines that exist do not know where
// their price came from, and the release before gets back what it had.
func TestPricesBeforeAndAfter000301And000302(t *testing.T) {
	const lists, lines = "000301_price_lists", "000302_where_prices_come_from"
	tx, run := rewind(t, "000304_units_in_sales", lines, lists)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('PL301','x') RETURNING id`)
	other := id(`INSERT INTO companies(code,name) VALUES('PL301B','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('pl301@example.test','x') RETURNING id`)
	seller := id(`INSERT INTO roles(name,description) VALUES('pl301 seller','x') RETURNING id`)
	reader := id(`INSERT INTO roles(name,description) VALUES('pl301 reader','x') RETURNING id`)
	id(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='sales.order.create' RETURNING role_id`, seller)
	id(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name='sales.order.view' RETURNING role_id`, reader)
	customer := id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('PL','x',$1,$2) RETURNING id`, company, user)
	category := id(`INSERT INTO categories(code,name) VALUES('PL301','x') RETURNING id`)
	unit := id(`INSERT INTO units(code,name) VALUES('PL301','x') RETURNING id`)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('PL301','x',$1,$2,5,$3) RETURNING id`, category, unit, company)
	order := id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES('PL301',$1,$2,CURRENT_DATE,'DRAFT',$3) RETURNING id`, company, customer, user)
	line := id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order) VALUES($1,$2,1,'PCS',4,4,1) RETURNING id`, order, product)

	may := func(role int64) int64 {
		return id(`SELECT COUNT(*) FROM role_permissions h JOIN permissions p ON p.id=h.permission_id WHERE h.role_id=$1 AND p.name LIKE 'sales.price.%'`, role)
	}
	require.NoError(t, run(lists+".up.sql"))
	require.NoError(t, run(lines+".up.sql"))
	require.EqualValues(t, 1, may(seller))
	require.Zero(t, may(reader))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM sales_order_lines WHERE id=$1 AND price_source IS NULL AND unit_price=4`, line))
	list := id(`INSERT INTO price_lists(company_id,name,currency,created_by) VALUES($1,'A','IDR',$2) RETURNING id`, company, user)
	id(`UPDATE customers SET price_list_id=$2 WHERE id=$1 RETURNING id`, customer, list)
	_, err := tx.Exec(t.Context(), `SAVEPOINT s`)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `UPDATE customers SET company_id=$2 WHERE id=$1`, customer, other)
	require.ErrorContains(t, err, "customers_price_list_fkey")
	_, err = tx.Exec(t.Context(), `ROLLBACK TO s`)
	require.NoError(t, err)

	require.NoError(t, run(lines+".down.sql"))
	require.NoError(t, run(lists+".down.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM sales_order_lines WHERE id=$1 AND unit_price=4`, line))
	require.Zero(t, may(seller))
	require.NoError(t, run(lists+".up.sql"))
	require.NoError(t, run(lines+".up.sql"))
}
