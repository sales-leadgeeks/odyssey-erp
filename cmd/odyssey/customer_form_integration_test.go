//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTheCustomerFormKeepsWhatWasTyped: after a mistake the form is still that of the same customer, with what somebody
// typed; a field that was emptied is stored empty; and what the form does not offer stays.
func TestTheCustomerFormKeepsWhatWasTyped(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, customer, _ := f.company("A")
		f.exec(`UPDATE customers SET phone='0811',notes='old',country='JP',credit_limit=5,is_active=FALSE WHERE id=$1`, customer)
		f.user("sales", company, "sales.customer.view", "sales.customer.create", "sales.customer.edit")
		c := f.signIn("sales")
		path := fmt.Sprintf("/sales/customers/%d/edit", customer)
		form, found := formTo(t, c.do(http.MethodGet, path, nil, nil).Body.String(), path)
		require.True(t, found)
		require.Equal(t, "JP", form.Get("country"), "a country that is not among the usual ones")
		form.Set("phone", "")
		form.Set("notes", "new")
		form.Set("credit_limit", "a lot")
		status, page := c.tell(path, form)
		require.Equal(t, http.StatusBadRequest, status)
		again, found := formTo(t, page, path)
		require.True(t, found, "not the form for a new one")
		require.Equal(t, []string{"new", "", "a lot"}, []string{again.Get("notes"), again.Get("phone"), again.Get("credit_limit")})
		form.Set("credit_limit", "7.50")
		status, page = c.tell(path, form)
		require.Equal(t, http.StatusSeeOther, status, page)
		require.Equal(t, "-|new|JP|7.50|false", f.text(`SELECT COALESCE(phone,'-')||'|'||notes||'|'||country||'|'||credit_limit::numeric(18,2)||'|'||is_active FROM customers WHERE id=$1`, customer))
		form, _ = formTo(t, c.do(http.MethodGet, path, nil, nil).Body.String(), path)
		form.Set("is_active", "true")
		_, page = c.tell(path, form)
		require.Contains(t, page, "with the buttons on their page", "that takes another permission")
		form.Del("is_active")
		form.Set("name", " ")
		status, _ = c.tell(path, form)
		require.Equal(t, http.StatusBadRequest, status, "a customer has a name")

		// The same for a new one.
		status, page = c.tell("/sales/customers", url.Values{"code": {"N" + f.suffix}, "name": {"Nova"}, "city": {"Bogor"}, "country": {"SG"}, "credit_limit": {"x"}, "payment_terms_days": {"14"}})
		require.Equal(t, http.StatusBadRequest, status)
		again, found = formTo(t, page, "/sales/customers")
		require.True(t, found)
		require.Equal(t, []string{"N" + f.suffix, "Nova", "Bogor", "SG", "x", "14"}, []string{again.Get("code"), again.Get("name"), again.Get("city"), again.Get("country"), again.Get("credit_limit"), again.Get("payment_terms_days")})
	})
}
