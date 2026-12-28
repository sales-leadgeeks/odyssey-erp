//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrdersKeepTheirTaxRateAfter000211: what an order was made with is what its invoices are compared with, also after
// the rate of the tax has changed.
func TestOrdersKeepTheirTaxRateAfter000211(t *testing.T) {
	const name = "000211_order_tax_rate"
	tx, run := rewind(t, "000304_units_in_sales", "000303_units_of_products", name) // whose view has the same name
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('TR211','x') RETURNING id`)
	supplier := id(`INSERT INTO suppliers(code,name,company_id) VALUES('TR211','x',$1) RETURNING id`, company)
	unit, kind := id(`INSERT INTO units(code,name) VALUES('TR211','x') RETURNING id`), id(`INSERT INTO categories(code,name,company_id) VALUES('TR211','x',$1) RETURNING id`, company)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('TR211','x',$1,$2,100,$3) RETURNING id`, kind, unit, company)
	tax := id(`INSERT INTO taxes(code,name,rate) VALUES('TR211','x',11) RETURNING id`)
	order := id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('TR211',$1,'APPROVED',$2) RETURNING id`, supplier, company)
	line := func(tax any) int64 {
		return id(`INSERT INTO po_lines(po_id,product_id,qty,price,tax_id) VALUES($1,$2,1,100,$3) RETURNING id`, order, product, tax)
	}
	rate := func(line int64) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT tax_pct::text FROM po_matching_facts WHERE po_id=$1 AND po_line_id=$2`, order, line).Scan(&out))
		return out
	}
	old, free := line(tax), line(nil)
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, []string{"11.00", "0.00"}, []string{rate(old), rate(free)})
	id(`UPDATE taxes SET rate=12 WHERE id=$1 RETURNING id`, tax)
	next := line(tax)
	id(`UPDATE po_lines SET qty=2 WHERE id=$1 RETURNING id`, old)
	require.Equal(t, []string{"11.00", "12.00"}, []string{rate(old), rate(next)})
	id(`UPDATE po_lines SET tax_id=$2 WHERE id=$1 RETURNING id`, free, tax)
	require.Equal(t, "12.00", rate(free), "it was given a tax now")
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "12.00", rate(old), "the release before reads the table")
	require.NoError(t, run(name+".up.sql"))
}
