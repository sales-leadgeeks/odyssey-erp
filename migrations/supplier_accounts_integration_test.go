//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAccountsAndBatchesOfEarlierReleases000228: they stay as they are, without a holder, a note or a file.
func TestAccountsAndBatchesOfEarlierReleases000228(t *testing.T) {
	const name = "000228_supplier_accounts_and_batches"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('SA228','x') RETURNING id`)
	supplier := id(`INSERT INTO suppliers(code,name,company_id) VALUES('SA228','x',$1) RETURNING id`, company)
	account := id(`INSERT INTO treasury_supplier_bank_accounts(company_id,supplier_id,bank_name,account_number,currency,effective_from,verification_status,created_by) VALUES($1,$2,'Bank','001','IDR',NOW(),'VERIFIED',1) RETURNING id`, company, supplier)
	batch := id(`INSERT INTO treasury_payment_batches(company_id,reference_code,currency,proposed_by,status,exported_file_hash) VALUES($1,'OLD','IDR',1,'EXPORTED','abc') RETURNING id`, company)
	for range 2 {
		require.NoError(t, run(name+".up.sql"))
		var is string
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT '['||a.holder||'] '||a.account_number||' ['||b.note||'] '||(b.exported_file IS NULL)||' '||b.exported_file_hash FROM treasury_supplier_bank_accounts a, treasury_payment_batches b WHERE a.id=$1 AND b.id=$2`, account, batch).Scan(&is))
		require.Equal(t, "[] 001 [] true abc", is)
		require.NoError(t, run(name+".down.sql"))
	}
	require.NoError(t, run(name+".up.sql"))
}
