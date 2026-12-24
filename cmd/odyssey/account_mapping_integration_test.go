//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountsOfAutomaticPostingsCanBeChosen(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	const page = "/accounting/account-mappings"
	admin := f.user("admin", company, "finance.gl.view", "finance.gl.edit", "org.edit")
	f.user("accountant", company, "finance.gl.view", "finance.gl.edit")
	account := func(code, kind string, owner any) string {
		return fmt.Sprint(f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,$2::account_type,$3) RETURNING id`, code+f.suffix[8:], kind, owner))
	}
	bank, private, sales := account("BANK", "ASSET", nil), account("OWN", "ASSET", company), account("SALES", "REVENUE", nil)
	f.exec(`DELETE FROM account_mappings WHERE key='ar.payment.cash'`)
	mapped := func() string {
		return f.text(`SELECT COALESCE((SELECT account_id::text FROM account_mappings WHERE module='AR' AND key='ar.payment.cash'),'')`)
	}
	form := func(id string) url.Values { return url.Values{"AR:ar.payment.cash": {id}, "AR:ar.invoice.ar": {""}} }
	receivable := f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.ar'`)

	c := f.signIn("accountant")
	body := c.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "AR:ar.payment.cash-missing")
	require.NotContains(t, body, "OWN"+f.suffix[8:], "all companies post through it")
	require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, page, form(bank), nil).Code)
	require.Empty(t, mapped())

	c = f.signIn("admin")
	for _, wrong := range []string{private, sales, "999999999"} {
		w := c.do(http.MethodPost, page, form(wrong), nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "cannot receive this posting")
		require.Empty(t, mapped())
	}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form(bank), nil).Code)
	require.Equal(t, bank, mapped())
	require.Equal(t, receivable, f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.ar'`), "left empty, it stays")
	c.do(http.MethodPost, page, form(bank), nil)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='account_mapping' AND entity_id='AR:ar.payment.cash' AND actor_id=$1 AND meta->>'to'=$2`, admin, bank), "saving the same again changes nothing")
	require.NotContains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "AR:ar.payment.cash-missing")
}
