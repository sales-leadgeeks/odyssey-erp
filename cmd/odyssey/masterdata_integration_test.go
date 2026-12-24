//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMasterDataBelongsToItsCompany(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	other, _, foreignSupplier := f.company("B")
	f.user("clerk", company, "master.view", "master.edit")
	f.user("steward", company, "master.view", "master.edit", "org.edit")
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'Unit') RETURNING id`, "U"+f.suffix)
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'Shared') RETURNING id`, "C"+f.suffix)
	clerk, steward := f.signIn("clerk"), f.signIn("steward")
	post := func(c *sweepClient, path string, form url.Values) (int, string) {
		w := c.do(http.MethodPost, path, form, nil)
		return w.Code, w.Header().Get("Location")
	}
	product := func(sku string, supplier int64, extra url.Values) url.Values {
		form := url.Values{"code": {sku + f.suffix}, "name": {"Bolt " + sku}, "category_id": {fmt.Sprint(category)}, "unit_id": {fmt.Sprint(unit)}, "price": {"12.50"}, "cost_method": {"AVG"}, "preferred_supplier_id": {fmt.Sprint(supplier)}, "is_active": {"on"}}
		for k, v := range extra {
			form[k] = v
		}
		return form
	}

	code, _ := post(clerk, "/masterdata/products", product("OWN", supplier, nil))
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, fmt.Sprintf("%d 12.50", company), f.text(`SELECT company_id||' '||ROUND(price,2) FROM products WHERE sku=$1`, "OWN"+f.suffix))
	for name, form := range map[string]url.Values{
		"another company's supplier": product("BAD", foreignSupplier, nil),
		"a price that is no number":  product("BAD", 0, url.Values{"price": {"NaN"}}),
		"shared without org.edit":    product("BAD", 0, url.Values{"for_everyone": {"on"}}),
	} {
		code, _ := post(clerk, "/masterdata/products", form)
		require.Equal(t, http.StatusBadRequest, code, name)
	}
	require.Zero(t, f.id(`SELECT COUNT(*) FROM products WHERE sku=$1`, "BAD"+f.suffix))
	require.NotContains(t, clerk.do(http.MethodGet, "/masterdata/products/new", nil, nil).Body.String(), "for_everyone")
	require.Contains(t, steward.do(http.MethodGet, "/masterdata/products/new", nil, nil).Body.String(), "for_everyone")
	code, _ = post(steward, "/masterdata/products", product("ALL", 0, url.Values{"for_everyone": {"on"}}))
	require.Equal(t, http.StatusSeeOther, code)
	all := f.id(`SELECT id FROM products WHERE sku=$1 AND company_id IS NULL`, "ALL"+f.suffix)
	edit := fmt.Sprintf("/masterdata/products/%d/edit", all)
	code, _ = post(clerk, edit, product("ALL", 0, url.Values{"name": {"Renamed"}}))
	require.Equal(t, http.StatusBadRequest, code, "every company uses it")
	code, _ = post(steward, edit, product("ALL", 0, url.Values{"name": {"Renamed"}}))
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, "Renamed", f.text(`SELECT name FROM products WHERE id=$1`, all))

	// Creating and changing a tax used to fail always.
	tax := url.Values{"code": {"PPN" + f.suffix}, "name": {"PPN"}, "rate": {"11.5"}}
	code, _ = post(clerk, "/masterdata/taxes", tax)
	require.Equal(t, http.StatusBadRequest, code)
	code, location := post(steward, "/masterdata/taxes", tax)
	require.Equal(t, http.StatusSeeOther, code)
	tax.Set("rate", "12")
	code, _ = post(steward, location+"/edit", tax)
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, "12.00", f.text(`SELECT ROUND(rate,2)::text FROM taxes WHERE code=$1`, "PPN"+f.suffix))

	// A supplier stays active when its form says so.
	code, location = post(clerk, "/masterdata/suppliers", url.Values{"code": {"NEW" + f.suffix}, "name": {"New"}, "is_active": {"on"}})
	require.Equal(t, http.StatusSeeOther, code)
	require.Equal(t, fmt.Sprintf("%d true", company), f.text(`SELECT company_id||' '||is_active FROM suppliers WHERE code=$1`, "NEW"+f.suffix))
	require.Contains(t, clerk.do(http.MethodGet, location+"/edit", nil, nil).Body.String(), `name="is_active" checked`)

	// Lists show the company's own and the shared records.
	list := clerk.do(http.MethodGet, "/masterdata/suppliers?limit=500&search="+f.suffix, nil, nil).Body.String()
	require.Contains(t, list, "SA"+f.suffix)
	require.NotContains(t, list, "SB"+f.suffix)
	list = clerk.do(http.MethodGet, "/masterdata/companies?limit=500&search="+f.suffix, nil, nil).Body.String()
	require.Contains(t, list, "A"+f.suffix)
	require.NotContains(t, list, "B"+f.suffix)
	require.Equal(t, http.StatusNotFound, steward.do(http.MethodGet, fmt.Sprintf("/masterdata/companies/%d", other), nil, nil).Code)
}

func TestMasterDataInUseIsNotDeleted(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	f.user("steward", company, "master.view", "master.edit", "org.edit")
	c := f.signIn("steward")
	exists := func(table string, id int64) bool { return f.id(`SELECT COUNT(*) FROM `+table+` WHERE id=$1`, id) == 1 }
	remove := func(kind string, id int64) {
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/masterdata/%s/%d/delete", kind, id), nil, nil).Code)
	}
	f.exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,10,'POSTED',NOW())`, "KEEP-"+f.suffix, customer)
	warehouse := f.warehouse(company, "W")
	branch := f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, warehouse)
	f.exec(`INSERT INTO prs(number,supplier_id,request_by,status,company_id) SELECT $1,$2,MIN(id),'DRAFT',$3 FROM users`, "PR"+f.suffix, supplier, company)
	remove("companies", company)
	remove("branches", branch)
	remove("suppliers", supplier)
	require.True(t, exists("companies", company))
	require.True(t, exists("branches", branch), "its warehouse would go with it")
	require.True(t, exists("suppliers", supplier))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ar_invoices WHERE number=$1`, "KEEP-"+f.suffix))
	remove("warehouses", warehouse)
	remove("branches", branch)
	require.False(t, exists("branches", branch))

	// The one who creates a company can open it, and delete it while it is empty.
	w := c.do(http.MethodPost, "/masterdata/companies", url.Values{"code": {"N" + f.suffix}, "name": {"New"}}, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	fresh := f.id(`SELECT id FROM companies WHERE code=$1`, "N"+f.suffix)
	require.True(t, strings.HasSuffix(w.Header().Get("Location"), fmt.Sprint(fresh)))
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Code)
	remove("companies", fresh)
	require.False(t, exists("companies", fresh))
}
