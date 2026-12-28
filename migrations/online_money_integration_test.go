//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOnlineMoneyBeforeAndAfter000206: a payment of an early release that names an invoice and has no allocation has
// settled it, and stays no credit. One on account is a credit, and the schema before cannot keep it.
func TestOnlineMoneyBeforeAndAfter000206(t *testing.T) {
	const name = "000206_online_money"
	tx, run := rewind(t, "000306_vat_on_advances", "000305_advances", name)
	ctx := context.Background()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	exec := func(query string, args ...any) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}
	company := id(`INSERT INTO companies(code,name) VALUES('ONM206','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('onm206@example.test','x') RETURNING id`)
	customer := id(`INSERT INTO customers(code,name,company_id,country,created_by) VALUES('ONM206','x',$1,'ID',$2) RETURNING id`, company, user)
	invoice := id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('ONM206',$1,'IDR',100,100,'POSTED',NOW(),NOW()) RETURNING id`, customer)
	pay := func(number string, amount float64) int64 {
		return id(`INSERT INTO ar_payments(number,ar_invoice_id,amount) VALUES($1,$2,$3) RETURNING id`, number, invoice, amount)
	}
	early, much := pay("ONM206-1", 40), pay("ONM206-2", 50)
	require.NoError(t, exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,20)`, much, invoice))
	refund := id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,refunds_id) VALUES('ONM206-3',$1,-5,$2) RETURNING id`, invoice, much)
	open := func(payment int64) int64 {
		return id(`SELECT COALESCE((SELECT open FROM payment_credits WHERE side='ar' AND id=$1),-1)::bigint`, payment)
	}
	require.Equal(t, []int64{-1, 25, -1}, []int64{open(early), open(much), open(refund)})
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, []int64{-1, 25, -1}, []int64{open(early), open(much), open(refund)}, "as before")

	second := id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,on_account) VALUES('ONM206-4',$1,60,TRUE) RETURNING id`, invoice)
	require.EqualValues(t, 60, open(second))
	give := `INSERT INTO ar_payments(number,ar_invoice_id,amount,refunds_id,provider_refund) VALUES($1,$2,-10,$3,'re_1')`
	require.NoError(t, exec(give, "ONM206-5", invoice, second))
	require.EqualValues(t, 50, open(second))
	require.NoError(t, exec(`SAVEPOINT once`))
	require.ErrorContains(t, exec(give, "ONM206-6", invoice, second), "uq_ar_payments_provider_refund")
	require.NoError(t, exec(`ROLLBACK TO once`))
	require.NoError(t, exec(give, "ONM206-7", invoice, much), "another payment, the same name")

	require.NoError(t, exec(`SAVEPOINT kept`))
	require.ErrorContains(t, run(name+".down.sql"), "no invoice waited for")
	require.NoError(t, exec(`ROLLBACK TO kept`))
	require.NoError(t, exec(`DELETE FROM ar_payments WHERE refunds_id=$1`, second))
	require.NoError(t, exec(`DELETE FROM ar_payments WHERE id=$1`, second))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, []int64{-1, 15}, []int64{open(early), open(much)})
	require.NoError(t, run(name+".up.sql"))
}
