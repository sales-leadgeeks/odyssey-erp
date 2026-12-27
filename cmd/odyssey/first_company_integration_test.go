//go:build integration

package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestACompanyKeepsItsBooksInItsCurrency, which somebody chooses when they make it.
func TestACompanyKeepsItsBooksInItsCurrency(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		f.user("owner", company, "master.view", "master.edit", "org.view", "org.edit")
		c := f.signIn("owner")
		require.Contains(t, c.do(http.MethodGet, "/masterdata/companies/new", nil, nil).Body.String(), `name="currency"`)
		make := func(code, money string) string {
			_, page := c.tell("/masterdata/companies", url.Values{"code": {code + f.suffix}, "name": {"New"}, "address": {"x"}, "currency": {money}})
			return page
		}
		require.Contains(t, make("USD", "usd"), "USD")
		require.Contains(t, make("IDR", ""), "IDR")
		require.Contains(t, make("BAD", "DOLLAR"), "code of three letters")
		require.Contains(t, make("BAD", "DEM"), "code of three letters", "nobody pays with it any more")
		_, page := c.tell("/masterdata/companies", url.Values{"code": {""}, "name": {"Forgot the code"}, "currency": {"SGD"}})
		require.Contains(t, page, `value="SGD"`, "what was typed is still there, as it cannot be corrected later")
		require.Contains(t, page, `value="Forgot the code"`)
		require.Contains(t, page, `action="/masterdata/companies"`)
		require.Equal(t, "IDR IDR, USD USD", f.text(`SELECT STRING_AGG(LEFT(code,3)||' '||base_currency,', ' ORDER BY code) FROM companies WHERE code IN ('USD'||$1,'IDR'||$1,'BAD'||$1)`, f.suffix))
		require.NotContains(t, c.do(http.MethodGet, "/masterdata/companies/"+f.text(`SELECT id::text FROM companies WHERE code='USD'||$1`, f.suffix)+"/edit", nil, nil).Body.String(), `name="currency"`)
	})
}
