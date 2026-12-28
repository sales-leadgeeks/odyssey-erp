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
	tx, run := rewind(t, "000306_vat_on_advances", "000305_advances", "000288_notes_on_opening_invoices", name)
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

// TestNotesBeforeAndAfter000288: a note with an account has no tax and asks for none, and an earlier release does not get
// one that it would post elsewhere.
func TestNotesBeforeAndAfter000288(t *testing.T) {
	const name = "000288_notes_on_opening_invoices"
	tx, run := rewind(t, name)
	require.NoError(t, run(name+".up.sql"))
	exec := func(query string) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query)
		require.NoError(t, err)
	}
	exec(`INSERT INTO companies(code,name) VALUES('NO288','x')`)
	exec(`INSERT INTO customers(code,name,company_id,created_by) SELECT 'NO288','x',c.id,(SELECT MIN(id) FROM users) FROM companies c WHERE c.code='NO288'`)
	exec(`INSERT INTO accounts(code,name,type) VALUES('NO288','x','EXPENSE')`)
	exec(`INSERT INTO ar_invoices(number,customer_id,company_id,total,status,due_at) SELECT 'NO288',id,company_id,5,'POSTED',NOW() FROM customers WHERE code='NO288'`)
	const note = `INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,reason,total,tax_amount,created_by,account_id) SELECT 'NO288'||$1::text,i.customer_id,i.id,'x',1,$2::numeric,c.created_by,CASE WHEN $3::boolean THEN (SELECT id FROM accounts WHERE code='NO288') END FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE i.number='NO288'`
	add := func(number, tax string, chosen bool) error {
		_, err := tx.Exec(t.Context(), note, number, tax, chosen)
		return err
	}
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, add("t", "0.1", true), "ar_credit_notes_by_amount")
	exec(`ROLLBACK TO before`)
	require.NoError(t, add("a", "0", true))
	require.NoError(t, add("b", "0.1", false))
	exec(`UPDATE ar_credit_notes SET status='POSTED' WHERE number LIKE 'NO288%'`)
	var asked string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT STRING_AGG(n.number,',') FROM tax_capture_outbox x JOIN ar_credit_notes n ON n.id=x.source_id WHERE x.source_type='AR_CREDIT_NOTE' AND n.number LIKE 'NO288%'`).Scan(&asked))
	require.Equal(t, "NO288b", asked)
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "notes on invoices from the opening balances")
	exec(`ROLLBACK TO before`)
	exec(`DELETE FROM ar_credit_notes WHERE number='NO288a'`)
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
