//go:build integration

package migrations

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestUnitsBeforeAndAfter000303: lines that exist are in the base unit and cost what they did, and the release before gets
// back an order in cartons as one in pieces.
func TestUnitsBeforeAndAfter000303(t *testing.T) {
	const name = "000303_units_of_products"
	tx, run := rewind(t, "000304_units_in_sales", name)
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
	refused := func(constraint, query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), "SAVEPOINT attempt")
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), query, args...)
		var problem *pgconn.PgError
		require.ErrorAs(t, err, &problem)
		require.Equal(t, "23514 "+constraint, problem.Code+" "+problem.ConstraintName)
		_, err = tx.Exec(t.Context(), "ROLLBACK TO attempt")
		require.NoError(t, err)
	}
	company := id(`INSERT INTO companies(code,name) VALUES('U303','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('u303@example.test','x') RETURNING id`)
	supplier := id(`INSERT INTO suppliers(code,name,company_id) VALUES('U303','x',$1) RETURNING id`, company)
	category := id(`INSERT INTO categories(code,name) VALUES('U303','x') RETURNING id`)
	piece, carton := id(`INSERT INTO units(code,name) VALUES('U303P','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('U303C','x') RETURNING id`)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('U303','x',$1,$2,5,$3) RETURNING id`, category, piece, company)
	unused := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('U303B','x',$1,$2,5,$3) RETURNING id`, category, piece, company)
	order := id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('U303',$1,'DRAFT',$2) RETURNING id`, supplier, company)
	line := id(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,5,2) RETURNING id`, order, product)
	const facts = `SELECT price||' '||line_ordered_qty FROM po_matching_facts WHERE po_line_id=$1`
	was := text(facts, line)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM po_lines WHERE id=$1 AND written_unit_id IS NULL AND qty=5 AND price=2`, line))
	require.Equal(t, was, text(facts, line))
	require.Equal(t, "10", text(`SELECT TRIM_SCALE(ordered_amount)::text FROM po_line_progress WHERE po_line_id=$1`, line))

	unit := id(`INSERT INTO product_units(product_id,unit_id,num,den,created_by) VALUES($1,$2,12,1,$3) RETURNING id`, product, carton, user)
	id(`UPDATE product_units SET num=10 WHERE id=$1 RETURNING id`, unit) // nothing has used it
	const add = `INSERT INTO po_lines(po_id,product_id,qty,price,written_unit_id,written_unit,written_num,written_den,written_qty,written_price) VALUES($1,$2,$3,10,$4,'U303C',$5,1,2,100) RETURNING id`
	refused("po_lines_written", add, order, product, 21, unit, 10)                        // two cartons are not 21
	refused("written_in_unit", add, order, product, 24, unit, 12)                         // it is 10
	refused("written_in_unit", add, order, unused, 20, unit, 10)                          // of another product
	refused("po_lines_written", `UPDATE po_lines SET written_unit='x' WHERE id=$1`, line) // of no unit
	in := id(add, order, product, 20, unit, 10)
	require.Equal(t, "200.00", text(`SELECT line_value::text FROM po_matching_facts WHERE po_line_id=$1`, in))
	refused("product_units_used", `UPDATE product_units SET num=12 WHERE id=$1`, unit)
	refused("product_units_used", `UPDATE product_units SET used=FALSE WHERE id=$1`, unit)
	id(`UPDATE product_units SET active=FALSE WHERE id=$1 RETURNING id`, unit)
	refused("products_base_unit", `UPDATE products SET unit_id=$2 WHERE id=$1`, product, carton)
	id(`UPDATE products SET unit_id=$2 WHERE id=$1 RETURNING id`, unused, carton)
	id(`UPDATE products SET unit_id=$2 WHERE id=$1 RETURNING id`, product, piece) // the same
	id(`INSERT INTO wms_barcode_aliases(company_id,barcode,product_id,product_unit_id) VALUES($1,'U303C',$2,$3) RETURNING id`, company, product, unit)
	id(`INSERT INTO wms_barcode_aliases(company_id,barcode,product_id) VALUES($1,'U303P',$2) RETURNING id`, company, product)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "10.0000 20.0000", text(facts, in), "ten pieces a carton")
	require.Equal(t, "U303P", text(`SELECT STRING_AGG(barcode,',') FROM wms_barcode_aliases WHERE company_id=$1`, company), "a carton is no piece")
	id(`UPDATE products SET unit_id=$2 WHERE id=$1 RETURNING id`, product, carton)
}
