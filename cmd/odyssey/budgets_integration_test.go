//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestABudgetBelongsToACompany: two companies plan with the same shared account, and
// neither sees or changes the amounts of the other.
func TestABudgetBelongsToACompany(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		a, _, _ := f.company("A")
		b, _, _ := f.company("B")
		f.user("ours", a, "finance.gl.view", "finance.gl.edit")
		f.user("reader", a, "finance.gl.view")
		f.user("theirs", b, "finance.gl.view", "finance.gl.edit")
		account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Rent','EXPENSE') RETURNING id`, "R"+f.suffix)
		own := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Own','EXPENSE',$2) RETURNING id`, "O"+f.suffix, a)
		bank := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "K"+f.suffix)
		ours, theirs := f.signIn("ours"), f.signIn("theirs")
		path := func(account int64) string { return fmt.Sprintf("/accounting/budgets/%d", account) }
		form := func(more ...string) url.Values {
			values := url.Values{"year": {"2031"}}
			for i := 0; i < len(more); i += 2 {
				values.Set(more[i], more[i+1])
			}
			return values
		}
		budget := func(company, account int64) string {
			return f.text(`SELECT COALESCE(STRING_AGG(period_month||'='||amount,' ' ORDER BY period_month),'') FROM accounting_budgets WHERE company_id=$1 AND account_id=$2 AND period_year=2031`, company, account)
		}
		_, page := ours.tell(path(account), form("month_1", "100.50", "month_2", "7"))
		require.Contains(t, page, "Budget saved")
		require.Contains(t, page, "107.50")
		require.Equal(t, "1=100.50 2=7.00", budget(a, account))
		require.NotContains(t, theirs.do(http.MethodGet, "/accounting/budgets?year=2031", nil, nil).Body.String(), "107.50")
		_, page = theirs.tell(path(account), form("whole_year", "1000"))
		require.Contains(t, page, "1000.00")
		require.Equal(t, "1=100.50 2=7.00", budget(a, account))
		require.Contains(t, budget(b, account), "11=83.33 12=83.37")
		report := ours.do(http.MethodGet, "/accounting/budget?period=2031-01", nil, nil).Body.String()
		require.Contains(t, report, "R"+f.suffix)
		require.Regexp(t, `IDR 100[.,]50`, report)
		require.NotRegexp(t, `IDR 83[.,]33`, report)

		// What somebody else changed meanwhile is not overwritten.
		code, page := ours.tell(path(account), form("month_1", "5", "month_2", "7.00", "opened_2", "7.00"))
		require.Equal(t, http.StatusConflict, code)
		require.Contains(t, page, "Somebody has changed this budget")
		require.Contains(t, page, `value="100.50"`)
		require.Equal(t, "1=100.50 2=7.00", budget(a, account))
		_, _ = ours.tell(path(account), form("month_1", "", "opened_1", "100.50", "month_2", "8", "opened_2", "7.00"))
		require.Equal(t, "2=8.00", budget(a, account), "an empty month has no budget")
		code, page = ours.tell(path(account), form("month_3", "1,5"))
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, page, "plain number")
		require.Contains(t, page, `value="1,5"`, "what was entered stays")

		// A year is spread over months as they were shown, or its parts do not add up.
		all := form("whole_year", "1200")
		for i := 1; i <= 12; i++ {
			all.Set(fmt.Sprint("opened_", i), "100.00")
		}
		f.exec(`UPDATE accounting_budgets SET amount=CASE WHEN period_month=5 THEN 500 ELSE 100 END WHERE company_id=$1 AND account_id=$2`, b, account)
		before := budget(b, account)
		code, _ = theirs.tell(path(account), all)
		require.Equal(t, http.StatusConflict, code)
		require.Equal(t, before, budget(b, account))
		for _, year := range []string{"", "20311", "abc"} {
			wrong := form("month_1", "9")
			wrong.Set("year", year)
			require.Equal(t, http.StatusBadRequest, ours.do(http.MethodPost, path(account), wrong, nil).Code, year)
		}

		require.Equal(t, http.StatusForbidden, f.signIn("reader").do(http.MethodPost, path(account), form("month_1", "1"), nil).Code)
		require.Contains(t, []int{http.StatusNotFound, http.StatusForbidden}, theirs.do(http.MethodPost, path(own), form("month_1", "1"), nil).Code)
		require.Equal(t, http.StatusNotFound, ours.do(http.MethodPost, path(bank), form("month_1", "1"), nil).Code, "only income and expenses are planned")
		require.Equal(t, "2=8.00", budget(a, account))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='budget.changed' AND entity_id=$1 AND meta->>'company_id'=$2`, fmt.Sprint(account), fmt.Sprint(a)))
	})
}
