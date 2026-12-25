//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNumbersBeforeAndAfter000212: nothing changes for a company until it lets Coretax give its numbers, and there is
// no way back once it does.
func TestNumbersBeforeAndAfter000212(t *testing.T) {
	const name = "000212_coretax_invoices"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('CX212','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('cx212@example.test','x') RETURNING id`)
	identity := id(`INSERT INTO company_tax_identities(company_id,legal_name,npwp,nitku,registered_address,effective_from,created_by) VALUES($1,'x','0123456789012345','0123456789012345000000','x','2020-01-01',$2) RETURNING id`, company, user)
	schema := id(`INSERT INTO tax_export_schemas(export_kind,version_code,schema_body,official_source_url,official_checksum,effective_from) VALUES('CORETAX_OUTPUT_VAT','CX212','x','https://x','x','2020-01-01') RETURNING id`)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM company_tax_identities WHERE id=$1 AND NOT coretax_numbers AND transaction_code='04'`, identity))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM tax_export_schemas WHERE id=$1 AND created_by IS NULL AND vat_rate IS NULL`, schema))
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM tax_export_schemas WHERE id=$1`, schema))
	require.NoError(t, run(name+".up.sql"))
	id(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE id=$1 RETURNING id`, identity)
	require.ErrorContains(t, run(name+".down.sql"), "Coretax gives the numbers")
}
