//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPayablesCompanyIsDerivedNotGuessed(t *testing.T) {
	const name = "000151_payables_company"
	tx, run := rewind(t, "000306_vat_on_advances", "000305_advances", "000225_receivables_by_company", name) // which asks for a company
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	buyer := id(`INSERT INTO companies(code,name) VALUES('PAY151A','a') RETURNING id`)
	seller := id(`INSERT INTO companies(code,name) VALUES('PAY151B','b') RETURNING id`)
	shared := id(`INSERT INTO suppliers(code,name) VALUES('PAY151S','shared') RETURNING id`)
	owned := id(`INSERT INTO suppliers(code,name,company_id) VALUES('PAY151O','owned',$1) RETURNING id`, seller)
	order := id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PAY151',$1,'APPROVED',$2) RETURNING id`, owned, buyer)
	invoice := func(number string, supplier int64, order, company any) int64 {
		return id(`INSERT INTO ap_invoices(number,supplier_id,po_id,company_id,total,status) VALUES($1,$2,$3,$4,1,'DRAFT') RETURNING id`, number, supplier, order, company)
	}
	want := map[int64]*int64{
		invoice("PAY151-1", owned, order, nil):   &buyer, // the order says more than the supplier
		invoice("PAY151-2", owned, nil, nil):     &seller,
		invoice("PAY151-3", shared, nil, nil):    nil, // anyone's: left for an administrator
		invoice("PAY151-4", shared, nil, seller): &seller,
	}
	require.NoError(t, run(name+".up.sql"))
	for invoice, company := range want {
		var got *int64
		require.NoError(t, tx.QueryRow(ctx, `SELECT company_id FROM ap_invoices WHERE id=$1`, invoice).Scan(&got))
		require.Equal(t, company, got)
	}
}
