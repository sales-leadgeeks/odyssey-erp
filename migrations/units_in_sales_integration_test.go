//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUnitsBeforeAndAfter000304: quotations and orders are worth what was written, before and after, and the release before
// can go on with an order in cartons.
func TestUnitsBeforeAndAfter000304(t *testing.T) {
	const name = "000304_units_in_sales"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('U304','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('u304@example.test','x') RETURNING id`)
	customer := id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('U304','x',$1,$2) RETURNING id`, company, user)
	category := id(`INSERT INTO categories(code,name) VALUES('U304','x') RETURNING id`)
	piece, carton := id(`INSERT INTO units(code,name) VALUES('U304P','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('U304C','x') RETURNING id`)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('U304','x',$1,$2,5,$3) RETURNING id`, category, piece, company)
	unit := id(`INSERT INTO product_units(product_id,unit_id,num,den,created_by) VALUES($1,$2,3,1,$3) RETURNING id`, product, carton, user)
	order := id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES('U304',$1,$2,CURRENT_DATE,'DRAFT',$3) RETURNING id`, company, customer, user)
	id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order) VALUES($1,$2,2,'U304P',4,8,1) RETURNING id`, order, product)
	list := id(`INSERT INTO price_lists(company_id,name,currency,created_by) VALUES($1,'A','IDR',$2) RETURNING id`, company, user)
	period := id(`INSERT INTO price_list_periods(company_id,price_list_id,valid_from,created_by) VALUES($1,$2,CURRENT_DATE,$3) RETURNING id`, company, list, user)
	id(`INSERT INTO price_list_lines(company_id,period_id,product_id,price) VALUES($1,$2,$3,5) RETURNING id`, company, period, product)
	worth := func() string { return text(`SELECT subtotal::text FROM sales_orders WHERE id=$1`, order) }
	require.Equal(t, "8.00", worth())

	require.NoError(t, run(name+".up.sql"))
	line := id(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,written_unit_id,written_unit,written_num,written_den,written_qty,written_price)
		VALUES($1,$2,3,'U304P',33.33,100,2,$3,'U304C',3,1,1,100) RETURNING id`, order, product, unit)
	require.Equal(t, "108.00", worth(), "and not 107.99")
	id(`INSERT INTO price_list_lines(company_id,period_id,product_id,price,product_unit_id) VALUES($1,$2,$3,14,$4) RETURNING id`, company, period, product, unit)
	_, err := tx.Exec(t.Context(), `SAVEPOINT twice`)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO price_list_lines(company_id,period_id,product_id,price) VALUES($1,$2,$3,6)`, company, period, product)
	require.ErrorContains(t, err, "price_list_lines_once", "the base unit has one price for a quantity, too")
	_, err = tx.Exec(t.Context(), `ROLLBACK TO twice`)
	require.NoError(t, err)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "108.00", worth(), "until somebody changes it")
	require.Equal(t, "3.0000 33.33", text(`SELECT quantity||' '||unit_price FROM sales_order_lines WHERE id=$1`, line))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM price_list_lines WHERE period_id=$1`, period))
	id(`UPDATE sales_order_lines SET unit_price=30 WHERE id=$1 RETURNING id`, line)
	require.Equal(t, "98.00", worth())
}
