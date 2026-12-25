//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestThirtyThousandIsNotThirty: 30.000 is thirty thousand for most people here, and was
// booked as thirty.
func TestThirtyThousandIsNotThirty(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, customer, supplier := f.company("A")
	_, c := f.everything("clerk", company)
	category, unit := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "CT"+f.suffix), f.id(`INSERT INTO units(code,name) VALUES($1,'x') RETURNING id`, "UT"+f.suffix)
	product, warehouse := f.product(company, "P"), f.warehouse(company, "W")
	receivable := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,posted_at) VALUES($1,$2,50000,'POSTED',NOW(),NOW()) RETURNING id`, "I"+f.suffix, customer)
	payable := f.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,total,status,due_at,posted_at) VALUES($1,$2,$3,50000,'POSTED',NOW(),NOW()) RETURNING id`, "B"+f.suffix, supplier, company)
	id := func(n int64) []string { return []string{fmt.Sprint(n)} }
	for _, form := range []struct {
		path, field, table string
		values             url.Values
	}{
		{"/finance/ar/invoices", "total", "ar_invoices", url.Values{"customer_id": id(customer), "due_date": {"2027-01-31"}}},
		{"/finance/ar/payments", "amount", "ar_payments", url.Values{"ar_invoice_id": id(receivable), "method": {"cash"}}},
		{"/finance/ap/payments", "amount", "ap_payments", url.Values{"supplier_id": id(supplier), "method": {"cash"}, "ap_invoice_id": id(payable), "allocation_amount": {"30000"}}},
		{"/finance/ap/payments", "allocation_amount", "ap_payments", url.Values{"supplier_id": id(supplier), "method": {"cash"}, "ap_invoice_id": id(payable), "amount": {"30000"}}},
		{"/finance/ap/matching-policies", "total_amount", "ap_matching_policies", url.Values{"name": {"x"}, "from": {"2027-01-01"}, "quantity_pct": {"0"}, "price_pct": {"0"}, "tax_pct": {"0"}}},
		{"/masterdata/products", "price", "products", url.Values{"code": {"30K" + f.suffix}, "name": {"x"}, "category_id": id(category), "unit_id": id(unit), "is_active": {"on"}}},
		{"/procurement/grns", "unit_cost", "grns", url.Values{"warehouse_id": id(warehouse), "supplier_id": id(supplier), "product_id": id(product), "qty": {"1.125"}}},
		{"/sales/customers", "credit_limit", "customers", url.Values{"code": {"30C" + f.suffix}, "name": {"x"}, "country": {"ID"}}},
		{"/approvals/policies", "min_amount", "approval_policies", url.Values{"name": {"x"}, "module": {"PO"}}},
	} {
		form.values.Set(form.field, "30.000")
		before := f.id(`SELECT COUNT(*) FROM ` + form.table)
		_, page := c.tell(form.path, form.values)
		require.Contains(t, page, "write 30000 or 30.00", "%s %s", form.path, form.field)
		require.Equal(t, before, f.id(`SELECT COUNT(*) FROM `+form.table), form.path)
	}
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, "/masterdata/products", nil, nil).Code)
}
