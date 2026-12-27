//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOpeningBalancesBeforeAndAfter000287: one opening at a time, whose invoices stand as long as it does, and an earlier
// release does not get what it would not understand.
func TestOpeningBalancesBeforeAndAfter000287(t *testing.T) {
	const name = "000287_opening_balances"
	tx, run := rewind(t, name)
	exec := func(query string) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query)
		require.NoError(t, err)
	}
	refused := func(why, query string) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(t.Context(), query)
		require.ErrorContains(t, err, why)
		exec(`ROLLBACK TO before`)
	}
	exec(`INSERT INTO companies(code,name) VALUES('OB287','x')`)
	exec(`INSERT INTO customers(code,name,company_id,created_by) SELECT 'OB287','x',c.id,(SELECT MIN(id) FROM users) FROM companies c WHERE c.code='OB287'`)
	exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) SELECT 'OB287-1',id,5,'VOID',NOW() FROM customers WHERE code='OB287'`)
	require.NoError(t, run(name+".up.sql"))

	const begin = `INSERT INTO company_openings(company_id,day,created_by,changed_by) SELECT c.id,'2025-06-30',u.id,u.id FROM companies c,(SELECT MIN(id) AS id FROM users) u WHERE c.code='OB287'`
	refused("company_openings_day_check", `INSERT INTO company_openings(company_id,day,created_by,changed_by) SELECT c.id,'2025-06-29',u.id,u.id FROM companies c,(SELECT MIN(id) AS id FROM users) u WHERE c.code='OB287'`)
	exec(begin)
	refused("company_openings_one", begin)
	refused("company_openings_says_who", `UPDATE company_openings SET status='POSTED'`)
	refused("ar_invoices_of_an_opening", `UPDATE ar_invoices SET opening_id=(SELECT MAX(id)+1 FROM company_openings),status='POSTED',issued_on='2025-06-01' WHERE number='OB287-1'`)
	refused("ar_invoices_opening_stands", `UPDATE ar_invoices SET opening_id=(SELECT MAX(id) FROM company_openings),issued_on='2025-06-01' WHERE number='OB287-1'`)
	exec(`UPDATE ar_invoices SET opening_id=(SELECT MAX(id) FROM company_openings),status='POSTED',issued_on='2025-06-01' WHERE number='OB287-1'`)
	refused("ar_invoices_opening_stands", `UPDATE ar_invoices SET status='VOID' WHERE number='OB287-1'`)
	refused("ar_invoices_of_an_opening", `DELETE FROM company_openings`)

	exec(`UPDATE company_openings SET status='POSTED',posted_at=NOW(),posted_by=created_by`)
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "undo them first")
	exec(`ROLLBACK TO before`)
	exec(`UPDATE company_openings SET status='UNDONE',undone_at=NOW(),undone_by=created_by,undone_reason='x'`)
	exec(`INSERT INTO company_openings(company_id,day,created_by,changed_by) SELECT company_id,day,created_by,changed_by FROM company_openings`)
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
