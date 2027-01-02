//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMoneyLeftOverByEarlierPayments: 000192 shows what payments of earlier releases left over, and
// can only be undone while nothing was paid back.
func TestMoneyLeftOverByEarlierPayments(t *testing.T) {
	const name = "000192_credits_of_payments"
	tx, run := rewind(t, "000309_changed_at", "000306_vat_on_advances", "000305_advances", "000193_retail_tax_documents", name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	exec := func(query string, args ...any) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}
	company := id(`INSERT INTO companies(code,name) VALUES('CRE192','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('cre192@example.test','x') RETURNING id`)
	customer := id(`INSERT INTO customers(code,name,company_id,country,created_by) VALUES('CRE192','x',$1,'ID',$2) RETURNING id`, company, user)
	invoice := id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('CRE192',$1,'IDR',100,100,'POSTED',NOW(),NOW()) RETURNING id`, customer)
	pay := func(number string, amount, allocated float64) int64 {
		payment := id(`INSERT INTO ar_payments(number,ar_invoice_id,amount) VALUES($1,$2,$3) RETURNING id`, number, invoice, amount)
		if allocated != 0 {
			require.NoError(t, exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,$3)`, payment, invoice, allocated))
		}
		return payment
	}
	exact, much, early := pay("CRE192-1", 30, 30), pay("CRE192-2", 50, 20), pay("CRE192-3", 40, 0)
	require.NoError(t, run(name+".up.sql"))
	open := func(payment int64) int64 {
		return id(`SELECT COALESCE((SELECT open FROM payment_credits WHERE side='ar' AND id=$1),-1)::bigint`, payment)
	}
	require.Equal(t, []int64{0, 30, -1}, []int64{open(exact), open(much), open(early)}, "a payment without allocations is no credit")
	require.EqualValues(t, 50, id(`SELECT balance::bigint FROM invoice_balances WHERE side='ar' AND id=$1`, invoice))

	require.NoError(t, exec(`SAVEPOINT kept`))
	require.Error(t, exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount) VALUES('CRE192-4',$1,-1)`, invoice), "a negative amount names its payment")
	require.NoError(t, exec(`ROLLBACK TO kept`))
	require.NoError(t, exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount,refunds_id) VALUES('CRE192-5',$1,-30,$2)`, invoice, much))
	require.EqualValues(t, 0, open(much))
	require.NoError(t, exec(`SAVEPOINT refunded`))
	require.ErrorContains(t, run(name+".down.sql"), "was paid back")
	require.NoError(t, exec(`ROLLBACK TO refunded`))
	require.NoError(t, exec(`DELETE FROM ar_payments WHERE number='CRE192-5'`))
	require.NoError(t, exec(`UPDATE ar_payment_allocations SET applied_on=CURRENT_DATE WHERE ar_payment_id=$1`, much))
	require.NoError(t, exec(`SAVEPOINT moved`))
	require.ErrorContains(t, run(name+".down.sql"), "was moved later")
	require.NoError(t, exec(`ROLLBACK TO moved`))
	require.NoError(t, exec(`UPDATE ar_payment_allocations SET applied_on=NULL WHERE ar_payment_id=$1`, much))
	require.NoError(t, run(name+".down.sql"))
}
