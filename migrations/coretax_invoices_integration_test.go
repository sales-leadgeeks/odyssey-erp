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
	refuses := func() {
		t.Helper()
		_, err := tx.Exec(t.Context(), `SAVEPOINT before_down`)
		require.NoError(t, err)
		require.ErrorContains(t, run(name+".down.sql"), "Coretax gives the numbers")
		_, err = tx.Exec(t.Context(), `ROLLBACK TO SAVEPOINT before_down`)
		require.NoError(t, err)
	}
	refuses()
	// Also when the company has stopped, but an invoice still has no number.
	id(`UPDATE company_tax_identities SET coretax_numbers=FALSE WHERE id=$1 RETURNING id`, identity)
	ledger := id(`INSERT INTO periods(code,start_date,end_date) VALUES('2004-01','2004-01-01','2004-01-31') RETURNING id`)
	period := id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) VALUES($1,$2,'2004-01','2004-01-01','2004-01-31','OPEN') RETURNING id`, ledger, company)
	month := id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) RETURNING id`, company, period)
	version := id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,source_url,source_checksum,created_by) VALUES('VAT','CX212','2004-01-01','x','x',$1) RETURNING id`, user)
	code := id(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind) VALUES($1,'CX212','x','VAT_OUTPUT') RETURNING id`, version)
	id(`INSERT INTO tax_documents(company_id,tax_period_id,source_type,source_id,source_number,source_posted_at,document_kind,direction,issue_date,counterparty_name,counterparty_tax_id,taxable_base,vat_amount,gross_amount,sign,tax_code_id,rule_version_id,source_hash,created_by)
		VALUES($1,$2,'AR_INVOICE',-1,'x',NOW(),'INVOICE','OUTPUT','2004-01-05','x','x',1,1,2,1,$3,$4,'x',$5) RETURNING id`, company, month, code, version, user)
	refuses()
}
