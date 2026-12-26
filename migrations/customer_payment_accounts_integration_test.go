//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCustomerPaymentsGetTheAccountsAlreadyInUse(t *testing.T) {
	const name = "000162_customer_payment_accounts"
	tx, run := rewind(t, "000219_account_mapping_by_company", name) // which changed the key of the table
	ctx := context.Background()
	account := func(code string) (id int64) {
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, code).Scan(&id))
		return id
	}
	mapped := func(key string) (id int64) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE((SELECT account_id FROM account_mappings WHERE module='AR' AND key=$1),0)`, key).Scan(&id))
		return id
	}
	_, err := tx.Exec(ctx, `DELETE FROM account_mappings`)
	require.NoError(t, err)
	require.NoError(t, run(name+".up.sql"), "nothing is mapped yet")
	require.Zero(t, mapped("ar.payment.cash"))

	receivable, cash, till := account("M154A"), account("M154B"), account("M154C")
	_, err = tx.Exec(ctx, `INSERT INTO account_mappings(module,key,account_id) VALUES('AR','ar.invoice.ar',$1),('POS','pos.cash',$3),('AP','ap.payment.cash',$2)`, receivable, cash, till)
	require.NoError(t, err)
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, receivable, mapped("ar.payment.ar"))
	require.Equal(t, cash, mapped("ar.payment.cash"), "the bank before the till")

	// What an accountant has chosen stays.
	_, err = tx.Exec(ctx, `UPDATE account_mappings SET account_id=$1 WHERE key='ar.payment.cash'`, till)
	require.NoError(t, err)
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, till, mapped("ar.payment.cash"))
	require.NoError(t, run(name+".down.sql"))
	require.Zero(t, mapped("ar.payment.ar"))
}
