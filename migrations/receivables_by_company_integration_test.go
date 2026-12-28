//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReceivablesAndPayablesGetTheirCompany: what is there gets the company of its customer, invoice or supplier; what
// has none stays without; the numbers go on where each company was; and two companies may use the same.
func TestReceivablesAndPayablesGetTheirCompany(t *testing.T) {
	const name = "000225_receivables_by_company"
	tx, run := rewind(t, "000306_vat_on_advances", "000305_advances", name)
	ctx := context.Background()
	id := func(query string, args ...any) (v int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	text := func(query string, args ...any) (v string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	user := id(`INSERT INTO users(email,password_hash) VALUES('r225@example.test','x') RETURNING id`)
	a := id(`INSERT INTO companies(code,name) VALUES('R225A','a') RETURNING id`)
	b := id(`INSERT INTO companies(code,name) VALUES('R225B','b') RETURNING id`)
	customer := func(company int64) int64 {
		return id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('R225','x',$1,$2) RETURNING id`, company, user)
	}
	ofA, ofB := customer(a), customer(b)
	shared := id(`INSERT INTO suppliers(code,name) VALUES('R225S','shared') RETURNING id`)
	invoice := func(number string, customer int64) int64 {
		return id(`INSERT INTO ar_invoices(number,customer_id,currency,total,status,due_at) VALUES($1,$2,'IDR',1,'POSTED',NOW()) RETURNING id`, number, customer)
	}
	first, second := invoice("INV-9901-00007", ofA), invoice("INV-9901-00009", ofB)
	typed := invoice("TYPED/1", ofB)
	payment := id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,paid_at,method,note) VALUES('PAY-9901-00003',$1,1,NOW(),'x','') RETURNING id`, second)
	bill := id(`INSERT INTO ap_invoices(number,supplier_id,company_id,total,status) VALUES('BILL-9901-00002',$1,$2,1,'POSTED') RETURNING id`, shared, a)
	nobodys := id(`INSERT INTO ap_invoices(number,supplier_id,total,status) VALUES('BILL-9901-00003',$1,1,'DRAFT') RETURNING id`, shared)
	// Of several invoices: the payment names none.
	paid := id(`INSERT INTO ap_payments(number,supplier_id,amount,paid_at,method,note) VALUES('APPAY-9901-00001',$1,1,NOW(),'x','') RETURNING id`, shared)
	_, err := tx.Exec(ctx, `INSERT INTO ap_payment_allocations(ap_payment_id,ap_invoice_id,amount) VALUES($1,$2,1)`, paid, bill)
	require.NoError(t, err)

	require.NoError(t, run(name+".up.sql"))
	for _, want := range []struct {
		table       string
		id, company int64
	}{{"ar_invoices", first, a}, {"ar_invoices", second, b}, {"ar_invoices", typed, b}, {"ar_payments", payment, b}, {"ap_invoices", bill, a}, {"ap_invoices", nobodys, 0}, {"ap_payments", paid, a}} {
		require.Equal(t, want.company, id(`SELECT COALESCE(company_id,0) FROM `+want.table+` WHERE id=$1`, want.id), "%s %d", want.table, want.id)
	}
	next := func(company int64) string {
		return text(`SELECT next_document_number('ar_invoices','number',$1,'INV','9901',5)`, company)
	}
	require.Equal(t, "INV-9901-00008", next(a))
	require.Equal(t, "INV-9901-00010", next(b))
	same := invoice("TYPED/1", ofA)
	require.Equal(t, a, id(`SELECT company_id FROM ar_invoices WHERE id=$1`, same), "the trigger fills it in")

	refused := func(what, query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, "SAVEPOINT s")
		require.NoError(t, err)
		_, err = tx.Exec(ctx, query, args...)
		require.ErrorContains(t, err, what)
		_, err = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT s")
		require.NoError(t, err)
	}
	refused("ar_invoices_number_company_key", `INSERT INTO ar_invoices(number,customer_id,currency,total,status,due_at) VALUES('TYPED/1',$1,'IDR',1,'DRAFT',NOW())`, ofA)
	refused("needs a company", `INSERT INTO ap_invoices(number,supplier_id,total,status) VALUES('X',$1,1,'DRAFT')`, shared)
	refused("belongs to company", `INSERT INTO ap_payments(number,ap_invoice_id,company_id,amount,paid_at,method,note) VALUES('X',$1,$2,1,NOW(),'x','')`, bill, b)
	// The number that a supplier has given its invoice counts in the company, too.
	billed := func(number string, company int64) string {
		return `INSERT INTO ap_invoices(number,supplier_id,supplier_document_number,company_id,total,status) VALUES('` + number + `',$1,'S-100',$2,1,'DRAFT')`
	}
	for number, company := range map[string]int64{"S1": a, "S2": b} {
		_, err := tx.Exec(ctx, billed(number, company), shared, company)
		require.NoError(t, err)
	}
	refused("idx_ap_invoices_supplier_doc", billed("S3", b), shared, b)
	require.ErrorContains(t, run(name+".down.sql"), "ar_invoices_number_key", "the earlier release cannot have both")
}
