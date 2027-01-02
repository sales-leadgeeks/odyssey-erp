//go:build integration

package migrations

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestChangesBeforeAndAfter000309: what there is has changed at the migration, and then with its lines and what settles it.
func TestChangesBeforeAndAfter000309(t *testing.T) {
	const name = "000309_changed_at"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	// What is written in a savepoint has a transaction number of its own, as if somebody else had written it.
	step := func(query string, args ...any) int64 {
		t.Helper()
		_, err := tx.Exec(t.Context(), `SAVEPOINT step`)
		require.NoError(t, err)
		out := id(query, args...)
		_, err = tx.Exec(t.Context(), `RELEASE step`)
		require.NoError(t, err)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('C309','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('c309@example.test','x') RETURNING id`)
	customer := id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('C309','x',$1,$2) RETURNING id`, company, user)
	category, piece, carton := id(`INSERT INTO categories(code,name) VALUES('C309','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('C309P','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('C309C','x') RETURNING id`)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('C309','x',$1,$2,5,$3) RETURNING id`, category, piece, company)
	invoice := func(number string) int64 {
		return step(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,created_by) VALUES($1,$2,'IDR',10,10,'POSTED',NOW(),$3) RETURNING id`, number, customer, user)
	}
	first, second := invoice("C309-1"), invoice("C309-2")

	require.NoError(t, run(name+".up.sql"))
	changed := func(table string, id int64) (at time.Time) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT changed_at FROM `+table+` WHERE id=$1`, id).Scan(&at))
		return at
	}
	start := changed("ar_invoices", first)
	require.Equal(t, start, changed("customers", customer))
	moves := func(table string, record int64, what func()) {
		t.Helper()
		before := changed(table, record)
		what()
		require.Greater(t, changed(table, record), before)
	}
	stays := func(table string, record int64, what func()) {
		t.Helper()
		before := changed(table, record)
		what()
		require.Equal(t, before, changed(table, record))
	}
	moves("ar_invoices", first, func() {
		stays("ar_invoices", second, func() {
			step(`INSERT INTO ar_invoice_lines(ar_invoice_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,'x',1,10,10,10) RETURNING id`, first, product)
		})
	})
	var payment int64
	moves("ar_invoices", second, func() {
		payment = step(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method,on_account) VALUES('C309-P',$1,10,NOW(),'CASH',TRUE) RETURNING id`, second)
		moves("ar_payments", payment, func() {
			step(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,4) RETURNING id`, payment, second)
		})
	})
	moves("ar_payments", payment, func() {
		step(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method,refunds_id) VALUES('C309-R',$1,-6,NOW(),'CASH',$2) RETURNING id`, second, payment)
	})
	moves("ar_invoices", first, func() { step(`UPDATE ar_invoice_lines SET description='y' WHERE ar_invoice_id=$1 RETURNING id`, first) })
	moves("ar_invoices", first, func() { step(`DELETE FROM ar_invoice_lines WHERE ar_invoice_id=$1 RETURNING id`, first) })
	// Master data that was saved without a change has not changed. That an order has used a unit is no change either.
	stays("customers", customer, func() { step(`UPDATE customers SET name=name,updated_at=NOW() WHERE id=$1 RETURNING id`, customer) })
	moves("customers", customer, func() { step(`UPDATE customers SET name='y' WHERE id=$1 RETURNING id`, customer) })
	stays("products", product, func() { step(`UPDATE products SET name=name WHERE id=$1 RETURNING id`, product) })
	var unit int64
	moves("products", product, func() {
		unit = step(`INSERT INTO product_units(product_id,unit_id,num,den,created_by) VALUES($1,$2,3,1,$3) RETURNING id`, product, carton, user)
	})
	stays("products", product, func() { step(`UPDATE product_units SET used=TRUE WHERE id=$1 RETURNING id`, unit) })
	stays("products", product, func() {
		step(`UPDATE product_units SET num=num,den=den,buys=buys,sells=sells,active=active WHERE id=$1 RETURNING id`, unit)
	})
	moves("products", product, func() { step(`UPDATE product_units SET sells=FALSE WHERE id=$1 RETURNING id`, unit) })

	require.NoError(t, run(name+".down.sql"))
	step(`INSERT INTO ar_invoice_lines(ar_invoice_id,product_id,description,quantity,unit_price,subtotal,total) VALUES($1,$2,'x',1,10,10,10) RETURNING id`, first, product)
	require.Zero(t, id(`SELECT COUNT(*) FROM information_schema.columns WHERE column_name='changed_at' AND table_schema='public' AND table_name IN ('ar_invoices','products')`))
	require.NoError(t, run(name+".up.sql"))
}
