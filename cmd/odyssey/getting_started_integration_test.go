//go:build integration

package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestACompanyIsToldWhatItStillNeeds on the dashboard and on a page, until all is there. Each step is done on the page that it
// leads to.
func TestACompanyIsToldWhatItStillNeeds(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company := f.id(`INSERT INTO companies(code,name) VALUES($1,'New') RETURNING id`, "NEW"+f.suffix)
		f.user("boss", company, "master.view", "master.edit", "finance.gl.view", "finance.gl.edit", "finance.period.close", "tax.view", "tax.config.manage", "users.view", "users.edit", "org.edit")
		f.user("buyer", company, "master.view", "master.edit")
		f.user("reader", company, "finance.gl.view", "sales.order.view")
		boss, buyer, reader := f.signIn("boss"), f.signIn("buyer"), f.signIn("reader")
		get := func(c *sweepClient, path string, want int) string {
			t.Helper()
			answer := c.do(http.MethodGet, path, nil, nil)
			require.Equal(t, want, answer.Code, "%s: %.300s", path, answer.Body)
			return answer.Body.String()
		}
		const page, line = "/getting-started", "This company is not ready for its first posting"
		open := func(what string) bool { return strings.Contains(get(boss, page, http.StatusOK), what) }
		require.Contains(t, get(boss, "/", http.StatusOK), line)
		require.Contains(t, get(buyer, "/", http.StatusOK), line)
		require.NotContains(t, get(reader, "/", http.StatusOK), line, "they can do nothing about it")
		get(reader, page, http.StatusForbidden)

		// The seed has a chart, units and tax rates for all companies. The rest is made on the page of each step.
		today := shared.BusinessToday()
		first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
		post := func(path string, form url.Values) {
			t.Helper()
			answer := boss.do(http.MethodPost, path, form, nil)
			require.Equal(t, http.StatusSeeOther, answer.Code, "%s: %.2000s", path, answer.Body)
		}
		require.True(t, open("A branch"))
		post("/masterdata/branches", url.Values{"code": {"B" + f.suffix}, "name": {"Main"}, "address": {"x"}})
		require.False(t, open("A branch"))
		require.True(t, open("A warehouse"))
		post("/masterdata/warehouses", url.Values{"code": {"W" + f.suffix}, "name": {"Main"}, "branch_id": {f.text(`SELECT id::text FROM branches WHERE company_id=$1`, company)}})
		require.False(t, open("A warehouse"))
		require.NotContains(t, get(buyer, "/", http.StatusOK), line, "what is left is for others")
		require.Contains(t, get(boss, "/", http.StatusOK), line)
		require.True(t, open("An open period for today"))
		post("/accounting/periods", url.Values{"name": {"P" + f.suffix[10:]}, "start_date": {first.Format(time.DateOnly)}, "end_date": {first.AddDate(0, 1, -1).Format(time.DateOnly)}})
		require.False(t, open("An open period for today"))
		f.exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE company_id=$1`, company)
		require.True(t, open("An open period for today"))
		f.exec(`UPDATE accounting_periods SET status='OPEN' WHERE company_id=$1`, company)
		require.True(t, open("A tax identity for today"))
		post("/tax/settings/identity", url.Values{"legal_name": {"PT Baru"}, "npwp": {"0123456789012000"}, "nitku": {"0123456789012000000000"}, "address": {"x"}, "identity_from": {first.Format(time.DateOnly)}})
		require.False(t, open("A tax identity for today"))
		require.False(t, open("A second person"))

		// The buyer sees all steps, and those of others without a link. A step that is not needed is out of the way.
		mine := get(buyer, page, http.StatusOK)
		require.Contains(t, mine, `href="/masterdata/warehouses"`)
		require.Contains(t, mine, "<strong>Periode / Periods</strong>")
		require.Equal(t, http.StatusForbidden, buyer.do(http.MethodPost, page+"/mappings/not-needed", nil, nil).Code)
		require.Equal(t, http.StatusNotFound, buyer.do(http.MethodPost, page+"/nothing/not-needed", nil, nil).Code)
		f.exec(`UPDATE rbac_user_role_assignments SET valid_to=NOW() WHERE company_id=$1 AND user_id<>(SELECT id FROM users WHERE email=$2)`, company, f.email("boss"))
		require.True(t, open("A second person"))
		require.Equal(t, http.StatusNotFound, boss.do(http.MethodPost, page+"/accounts/not-needed", nil, nil).Code, "no company does without")
		post(page+"/people/not-needed", nil)
		post(page+"/people/not-needed", nil)
		require.False(t, open("A second person"))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='setup.not_needed'`, company))
		post(page+"/people/needed", nil)
		require.True(t, open("A second person"))
		for _, step := range []string{"mappings", "tax-rates", "units", "worker", "people"} {
			post(page+"/"+step+"/not-needed", nil)
		}
		require.True(t, open("Everything is ready"))
		require.NotContains(t, get(boss, "/", http.StatusOK), line)
	})
}

// TestCoreHasNoListOfSteps, neither the page nor the line that leads to it.
func TestCoreHasNoListOfSteps(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company := f.id(`INSERT INTO companies(code,name) VALUES($1,'New') RETURNING id`, "NEW"+f.suffix)
	f.user("boss", company, "master.view", "master.edit", "finance.gl.edit")
	boss := f.signIn("boss")
	home := boss.do(http.MethodGet, "/", nil, nil)
	require.Equal(t, http.StatusOK, home.Code)
	require.NotContains(t, home.Body.String(), "getting-started")
	require.Equal(t, http.StatusNotFound, boss.do(http.MethodGet, "/getting-started", nil, nil).Code)
}
