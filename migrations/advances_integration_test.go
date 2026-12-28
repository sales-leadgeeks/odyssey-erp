//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAdvancesBeforeAndAfter000305: a payment names an invoice or is an advance of somebody, never neither, and an earlier
// release does not get what it would not find. What there was says the same before and after.
func TestAdvancesBeforeAndAfter000305(t *testing.T) {
	const name = "000305_advances"
	tx, run := rewind(t, "000306_vat_on_advances", name)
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
	text := func(query string) (said string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query).Scan(&said))
		return said
	}
	exec(`INSERT INTO companies(code,name) VALUES('AD305','x'),('AD305B','y')`)
	exec(`INSERT INTO customers(code,name,company_id,created_by) SELECT 'AD305',c.code,c.id,(SELECT MIN(id) FROM users) FROM companies c WHERE c.code LIKE 'AD305%'`)
	exec(`INSERT INTO suppliers(code,name,company_id) SELECT 'AD305','x',c.id FROM companies c WHERE c.code='AD305'`)
	exec(`INSERT INTO accounts(code,name,type) VALUES('AD305','x','LIABILITY')`)
	exec(`INSERT INTO roles(name,description) VALUES('AD305','x')`)
	exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r,permissions p WHERE r.name='AD305' AND p.name='finance.ap.payment'`)
	// 60 of 100 settle an invoice of a customer, and all of 40 one of a supplier, which a refund of 5 follows.
	exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,posted_at) SELECT 'AD305',id,60,'POSTED',NOW(),NOW() FROM customers WHERE code='AD305' AND name='AD305'`)
	exec(`INSERT INTO ar_payments(number,ar_invoice_id,amount) SELECT 'AD305',id,100 FROM ar_invoices WHERE number='AD305'`)
	exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) SELECT p.id,p.ar_invoice_id,60 FROM ar_payments p WHERE p.number='AD305'`)
	const announcers = `SELECT STRING_AGG(pg_get_triggerdef(oid),'; ' ORDER BY tgrelid::regclass::text) FROM pg_trigger WHERE tgname='announce' AND tgrelid IN ('ar_payments'::regclass,'ap_payments'::regclass)`
	told := text(announcers)
	require.NotContains(t, told, "WHEN")
	const unused = `SELECT COALESCE(STRING_AGG(k.side||' '||k.open||' '||u.amount,', '),'none') FROM payment_credits k JOIN unused_money(CURRENT_DATE) u ON u.side=k.side AND u.payment_id=k.id WHERE k.number LIKE 'AD305%'`
	require.Equal(t, "ar 40.0000 40.0000", text(unused))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "ar 40.0000 40.0000", text(unused))
	require.Equal(t, "admin only", text(`SELECT CASE WHEN COUNT(*) FILTER (WHERE LOWER(TRIM(r.name)) NOT IN ('admin','administrator'))=0 THEN 'admin only' ELSE 'others' END FROM role_permissions h JOIN roles r ON r.id=h.role_id JOIN permissions p ON p.id=h.permission_id WHERE p.name='finance.ap.advance'`))

	const advance = `INSERT INTO ar_payments(number,customer_id,advance_account_id,amount,currency,base_amount,fx_rate) SELECT 'AD305-1',c.id,a.id,30,'IDR',30,1 FROM customers c,accounts a WHERE c.name='AD305' AND a.code='AD305'`
	refused("needs a company", `INSERT INTO ar_payments(number,amount) VALUES('AD305-0',5)`)
	refused("ar_payments_of_whom", `INSERT INTO ar_payments(number,customer_id,amount) SELECT 'AD305-0',id,5 FROM customers WHERE name='AD305'`)
	refused("ar_payments_of_whom", `UPDATE ar_payments SET advance_account_id=(SELECT id FROM accounts WHERE code='AD305') WHERE number='AD305'`)
	refused("ap_payments_of_whom", `INSERT INTO ap_payments(number,company_id,advance_account_id,amount,currency,base_amount,fx_rate) SELECT 'AD305-0',c.id,a.id,5,'IDR',5,1 FROM companies c,accounts a WHERE c.code='AD305' AND a.code='AD305'`)
	exec(advance)
	refused("ar_payments_order_fkey", `UPDATE ar_payments SET sales_order_id=0 WHERE number='AD305-1'`)
	require.Equal(t, "AD305 30.00", text(`SELECT c.code||' '||u.amount FROM unused_money(CURRENT_DATE) u JOIN companies c ON c.id=u.company_id WHERE u.advance_account_id=(SELECT id FROM accounts WHERE code='AD305')`))

	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "advances of customers or to suppliers")
	exec(`ROLLBACK TO before`)
	exec(`DELETE FROM ar_payments WHERE number='AD305-1'`)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "ar 40.0000 40.0000", text(unused))
	require.Equal(t, told, text(announcers))
	require.NoError(t, run(name+".up.sql"))
}

// TestVATOfAdvancesBeforeAndAfter000306: only an advance has VAT, less than its amount and in whole rupiah, and it asks for
// a tax record as it is stored. An earlier release does not get one.
func TestVATOfAdvancesBeforeAndAfter000306(t *testing.T) {
	const name = "000306_vat_on_advances"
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
	text := func(query string) (said string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query).Scan(&said))
		return said
	}
	exec(`INSERT INTO companies(code,name) VALUES('VA306','x')`)
	exec(`INSERT INTO customers(code,name,company_id,created_by) SELECT 'VA306','VA306',c.id,(SELECT MIN(id) FROM users) FROM companies c WHERE c.code='VA306'`)
	exec(`INSERT INTO accounts(code,name,type) VALUES('VA306','x','LIABILITY')`)
	insert := func(number, columns, values string) string {
		return `INSERT INTO ar_payments(number,customer_id,advance_account_id,amount,currency,base_currency,base_amount,fx_rate,created_by` + columns + `) SELECT '` + number + `',c.id,a.id,111,'IDR','IDR',111,1,(SELECT MIN(id) FROM users)` + values + ` FROM customers c,accounts a WHERE c.code='VA306' AND a.code='VA306'`
	}
	exec(insert("VA306-1", "", ""))
	const left = `SELECT STRING_AGG(k.number||' '||k.open||' '||u.amount,', ' ORDER BY k.id) FROM payment_credits k JOIN unused_money(CURRENT_DATE) u ON u.side=k.side AND u.payment_id=k.id WHERE k.number LIKE 'VA306%'`
	require.Equal(t, "VA306-1 111.00 111.00", text(left))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "VA306-1 111.00 111.00", text(left))
	refused("ar_payments_vat", insert("VA306-2", ",vat,vat_base", ",11,11"))
	refused("ar_payments_vat", insert("VA306-2", ",vat,vat_base,vat_account_id", ",111,111,a.id"))
	refused("ar_payments_vat", insert("VA306-2", ",vat,vat_base,vat_account_id", ",-11,-11,a.id"))
	refused("ar_payments_vat", insert("VA306-2", ",vat,vat_base,vat_account_id", ",11,11.5,a.id"))
	exec(insert("VA306-2", ",vat,vat_base,vat_account_id", ",11,11,a.id"))
	require.Equal(t, "11.00 11.00 AR_ADVANCE", text(`SELECT u.vat||' '||u.vat_base||' '||(SELECT o.source_type FROM tax_capture_outbox o WHERE o.source_type='AR_ADVANCE' AND o.source_id=u.payment_id) FROM unused_money(CURRENT_DATE) u JOIN ar_payments p ON p.id=u.payment_id WHERE u.side='ar' AND p.number='VA306-2'`))
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM tax_capture_outbox o JOIN ar_payments p ON p.id=o.source_id WHERE o.source_type='AR_ADVANCE' AND p.number='VA306-1'`))

	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "advances with VAT")
	exec(`ROLLBACK TO before`)
	exec(`DELETE FROM tax_capture_outbox WHERE source_type='AR_ADVANCE'`)
	exec(`DELETE FROM ar_payments WHERE number='VA306-2'`)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "VA306-1 111.00 111.00", text(left))
	require.NoError(t, run(name+".up.sql"))
}
