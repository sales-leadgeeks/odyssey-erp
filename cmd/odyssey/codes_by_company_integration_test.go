//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTwoCompaniesUseTheSameCodes: each has its HQ, its supplier S1 and its account 1101, and neither learns of the
// other. Within a company a code is there once, and what all share stays one of a kind.
func TestTwoCompaniesUseTheSameCodes(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	rights := []string{"master.view", "master.edit", "org.view", "org.edit", "finance.gl.view", "finance.gl.edit"}
	f.user("one", first, rights...)
	f.user("two", second, rights...)
	code := "C" + f.suffix[8:]
	category := f.id(`INSERT INTO categories(code,name) VALUES($1,'x') RETURNING id`, "K"+f.suffix)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,'x') RETURNING id`, "U"+f.suffix)
	forms := []struct {
		table, column, path string
		form                url.Values
	}{
		{"suppliers", "code", "/masterdata/suppliers", url.Values{"code": {code}, "name": {"S"}, "is_active": {"true"}}},
		{"categories", "code", "/masterdata/categories", url.Values{"code": {code}, "name": {"K"}}},
		{"products", "sku", "/masterdata/products", url.Values{"code": {code}, "name": {"P"}, "category_id": {fmt.Sprint(category)}, "unit_id": {fmt.Sprint(unit)}, "price": {"1"}, "is_active": {"on"}}},
		{"branches", "code", "/masterdata/branches", url.Values{"code": {code}, "name": {"HQ"}}},
		{"accounts", "code", "/accounting/coa", url.Values{"code": {code}, "name": {"Kas"}, "type": {"ASSET"}, "is_active": {"true"}}},
	}
	count := func(table, column string) string {
		return f.text(`SELECT COUNT(*)::text FROM `+table+` WHERE `+column+`=$1`, code)
	}
	for _, name := range []string{"one", "two"} {
		c := f.signIn(name)
		company := map[string]int64{"one": first, "two": second}[name]
		want := map[string]string{"one": "1", "two": "2"}[name]
		for _, x := range forms {
			if x.table == "branches" {
				x.form.Set("company_id", fmt.Sprint(company))
			}
			w := c.do(http.MethodPost, x.path, x.form, nil)
			require.Equal(t, http.StatusSeeOther, w.Code, "%s %s: %s", name, x.table, w.Body.String())
			require.Equal(t, want, count(x.table, x.column), x.table)
			again, body := c.tell(x.path, x.form)
			require.Equal(t, want, count(x.table, x.column), x.table)
			require.NotEqual(t, http.StatusInternalServerError, again, x.table)
			require.Regexp(t, `(?i)already`, body, "%s says why", x.table)
		}
		branch := f.id(`SELECT id FROM branches WHERE code=$1 AND company_id=$2`, code, company)
		form := url.Values{"code": {code}, "name": {"W"}, "branch_id": {fmt.Sprint(branch)}}
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/masterdata/warehouses", form, nil).Code)
		require.Equal(t, want, count("warehouses", "code"))
		other := f.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, company, code+"2")
		form.Set("branch_id", fmt.Sprint(other))
		_, body := c.tell("/masterdata/warehouses", form)
		require.Equal(t, want, count("warehouses", "code"), "another branch of the same company")
		require.Regexp(t, `(?i)already`, body)
	}

	// What all companies share, and what one of them has.
	refused := func(sql string, args ...any) string {
		_, err := f.pool.Exec(t.Context(), sql, args...)
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, "23505", pg.Code)
		return pg.ConstraintName
	}
	require.Equal(t, "accounts_code_key", refused(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET')`, code))
	require.Equal(t, "suppliers_code_key", refused(`UPDATE suppliers SET company_id=NULL WHERE code=$1 AND company_id=$2`, code, first))
	f.exec(`INSERT INTO products(sku,name,category_id,unit_id,price) VALUES($1,'x',$2,$3,1)`, code+"S", category, unit)
	require.Equal(t, "products_sku_key", refused(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'x',$2,$3,1,$4)`, code+"S", category, unit, first))
	require.Equal(t, "products_sku_key", refused(`INSERT INTO products(sku,name,category_id,unit_id,price) VALUES($1,'x',$2,$3,1)`, code+"S", category, unit))

	// At the same moment.
	for round := range 8 {
		var wg sync.WaitGroup
		var stored [2]int64
		for i, owner := range []any{nil, first} {
			wg.Go(func() {
				tag, err := f.pool.Exec(t.Context(), `INSERT INTO categories(code,name,company_id) VALUES($1,'x',$2)`, fmt.Sprint(code, "R", round), owner)
				if stored[i] = tag.RowsAffected(); err != nil {
					assert.ErrorContains(t, err, "23505")
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, stored[0]+stored[1], "one of the two")
	}
}
