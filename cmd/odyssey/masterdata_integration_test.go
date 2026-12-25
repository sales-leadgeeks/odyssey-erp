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

func TestChartOfAccountsCanBeEdited(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	editor := f.user("editor", company, "finance.gl.view", "finance.gl.edit")
	f.user("reader", company, "finance.gl.view")
	c, reader := f.signIn("editor"), f.signIn("reader")
	code := func(s string) string { return s + f.suffix[8:] }
	form := func(c, name, kind string, parent int64) url.Values {
		return url.Values{"code": {code(c)}, "name": {name}, "type": {kind}, "parent_id": {fmt.Sprint(parent)}, "is_active": {"on"}}
	}
	post := func(path string, v url.Values) int { return c.do(http.MethodPost, path, v, nil).Code }
	id := func(c string) int64 { return f.id(`SELECT COALESCE(MIN(id),0) FROM accounts WHERE code=$1`, code(c)) }

	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, "/accounting/coa", form("R", "x", "ASSET", 0), nil).Code)
	require.Equal(t, http.StatusSeeOther, post("/accounting/coa", form("P", "Cash", "ASSET", 0)))
	parent := id("P")
	require.EqualValues(t, company, f.id(`SELECT company_id FROM accounts WHERE id=$1`, parent))
	require.Equal(t, http.StatusSeeOther, post("/accounting/coa", form("K", "Petty cash", "ASSET", parent)))
	child := id("K")
	foreign := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Foreign','ASSET',$2) RETURNING id`, code("F"), other)
	shared := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Shared','ASSET') RETURNING id`, code("S"))
	for name, v := range map[string]url.Values{
		"a code that is taken":     form("P", "Twice", "ASSET", 0),
		"another company's parent": form("X", "x", "ASSET", foreign),
		"a parent of another type": form("X", "x", "REVENUE", parent),
		"an unknown type":          form("X", "x", "MAGIC", 0),
		"no name":                  form("X", " ", "ASSET", 0),
	} {
		require.Equal(t, http.StatusBadRequest, post("/accounting/coa", v), name)
	}
	require.Zero(t, id("X"))
	edit := func(id int64) string { return fmt.Sprintf("/accounting/coa/%d/edit", id) }
	require.Equal(t, http.StatusBadRequest, post(edit(parent), form("P", "Cash", "ASSET", child)), "a circle")
	require.Equal(t, http.StatusNotFound, post(edit(foreign), form("F", "Mine", "ASSET", 0)))
	require.Equal(t, http.StatusForbidden, post(edit(shared), form("S", "Mine", "ASSET", 0)))
	require.Equal(t, http.StatusSeeOther, post(edit(child), form("K", "Petty cash box", "ASSET", parent)))
	require.Contains(t, c.do(http.MethodGet, edit(child), nil, nil).Body.String(), "Petty cash box")

	_, ledger := f.period(company, 2083, 1)
	entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,status) SELECT id,start_date,'SUITE','x','POSTED' FROM periods WHERE id=$1 RETURNING id`, ledger)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,1,0,$3)`, entry, child, company)
	require.Equal(t, http.StatusBadRequest, post(edit(child), form("K", "Petty cash box", "EXPENSE", 0)), "it has entries")

	list := c.do(http.MethodGet, "/accounting/coa", nil, nil).Body.String()
	require.Contains(t, list, code("K"))
	require.Contains(t, list, code("S"))
	require.NotContains(t, list, code("F"))
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='account' AND actor_id=$1`, editor))
}

func TestRateCardForm(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	f.user("planner", company, "logistics.freight.view", "logistics.freight.manage")
	f.user("reader", company, "logistics.freight.view")
	c := f.signIn("planner")
	form := func(rate, until string) url.Values {
		return url.Values{"origin_city": {"Kediri"}, "origin_country": {"ID"}, "destination_city": {"Surabaya"}, "destination_country": {"ID"}, "service_level": {"EXPRESS"}, "currency": {"idr"}, "base_rate": {rate}, "per_kg_rate": {"1500.50"}, "effective_date": {"2026-02-01"}, "expiration_date": {until}}
	}
	cards := func() int64 { return f.id(`SELECT COUNT(*) FROM rate_cards WHERE company_id=$1`, company) }
	require.Equal(t, http.StatusForbidden, f.signIn("reader").do(http.MethodPost, "/logistics/rate-cards/new", form("1", ""), nil).Code)
	for _, bad := range []url.Values{form("NaN", ""), form("-5", ""), form("", ""), form("10", "2026-01-01")} {
		w := c.do(http.MethodPost, "/logistics/rate-cards/new", bad, nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), `value="Kediri"`, "what was typed stays")
	}
	require.Zero(t, cards())
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/logistics/rate-cards/new", form("250000", "2026-12-31"), nil).Code)
	require.EqualValues(t, 1, cards())
	require.Contains(t, c.do(http.MethodGet, "/logistics/rate-cards", nil, nil).Body.String(), "Surabaya")
}

// TestDeletingLooksForRealReferences: a column that names the record without a
// foreign key counts, one that only shares its name with another table does not.
func TestDeletingLooksForRealReferences(t *testing.T) {
	f := newHTTPSuite(t)
	home, _, _ := f.company("A")
	admin := f.user("admin", home, "org.view", "org.edit", "masterdata.view", "masterdata.edit", "master.view", "master.edit")
	c := f.signIn("admin")

	// A company whose only trace is a line in the ledger.
	company, _, _ := f.company("B")
	f.exec(`DELETE FROM customers WHERE company_id=$1`, company)
	f.exec(`DELETE FROM suppliers WHERE company_id=$1`, company)
	_, ledger := f.period(home, 2077, 1)
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "D"+f.suffix[8:])
	entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,memo,posted_by,status) VALUES($1,'2077-01-05','SUITE','x',$2,'POSTED') RETURNING id`, ledger, admin)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,5,0,$3),($1,$2,0,5,$3)`, entry, account, company)
	c.do(http.MethodPost, fmt.Sprintf("/masterdata/companies/%d/delete", company), nil, nil)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM companies WHERE id=$1`, company))

	// A product category with the number of a used fixed asset category.
	number := f.id(`SELECT 1000000 + MOD($1::bigint, 1000000000)`, f.suffix)
	f.exec(`INSERT INTO categories(id,code,name,company_id) VALUES($1,$2,'unused',$3)`, number, "K"+f.suffix, home)
	f.exec(`INSERT INTO fixed_asset_categories(id,company_id,code,name,asset_account_id,accumulated_depreciation_account_id,depreciation_expense_account_id,useful_life_months) VALUES($1,$2,'X','x',$3,$3,$3,12)`, number, home, account)
	f.exec(`INSERT INTO fixed_assets(company_id,category_id,number,name,acquisition_date,in_service_date,acquisition_cost,residual_value,useful_life_months) VALUES($1,$2,$3,'x','2026-01-01','2026-01-01',1,0,12)`, home, number, "FA"+f.suffix)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, fmt.Sprintf("/masterdata/categories/%d/delete", number), nil, nil).Code)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM categories WHERE id=$1`, number))
}
