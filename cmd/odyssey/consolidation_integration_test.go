//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestAGroupAddsUpItsMembers reads the ledgers of two companies with their own currencies,
// over two months.
func TestAGroupAddsUpItsMembers(t *testing.T) {
	for i, profile := range []string{"v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			home, _, _ := f.company("A")
			abroad, _, _ := f.company("B")
			stranger, _, _ := f.company("C")
			f.exec(`UPDATE companies SET name='PT Rumah' WHERE id=$1`, home)
			f.exec(`UPDATE companies SET name='Abroad Ltd',base_currency='USD' WHERE id=$1`, abroad)
			user := f.user("controller", home, shared.PermFinanceConsolView, shared.PermFinanceConsolExport)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2`, abroad, user)
			c := f.signIn("controller")
			c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(home)}}, nil)
			_, first := f.period(home, 2012+i, 2)
			_, second := f.period(home, 2012+i, 3)
			codeOf := func(period int64) string { return f.text(`SELECT TO_CHAR(start_date,'YYYY-MM') FROM periods WHERE id=$1`, period) }

			group := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, "Group"+f.suffix)
			other := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, "Hidden"+f.suffix)
			f.exec(`INSERT INTO consol_members(group_id,company_id) VALUES($1,$2),($1,$3),($4,$2),($4,$5)`, group, home, abroad, other, stranger)
			target := map[string]int64{}
			for code, kind := range map[string]string{"1000": "ASSET", "1900": "ASSET", "3000": "EQUITY", "4000": "REVENUE", "6000": "EXPENSE"} {
				target[code] = f.id(`INSERT INTO consol_group_accounts(group_id,code,name,type) VALUES($1,$2,$3,$4::account_type) RETURNING id`, group, code, "G"+code, kind)
			}
			account := func(company int64, code, kind, to string) int64 {
				id := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3::account_type,$4) RETURNING id`, fmt.Sprintf("%s%d%s", code, company, f.suffix[12:]), code, kind, company)
				if to != "" {
					f.exec(`INSERT INTO account_map(group_id,company_id,local_account_id,group_account_id) VALUES($1,$2,$3,$4)`, group, company, id, target[to])
				}
				return id
			}
			post := func(period, company, debit, credit int64, amount string) {
				entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,posted_by) SELECT id,end_date,'SUITE',$2::uuid,'x',$3 FROM periods WHERE id=$1 RETURNING id`, period, uuid.NewString(), user)
				f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$4::numeric,0,$5),($1,$3,0,$4::numeric,$5)`, entry, debit, credit, amount, company)
			}
			cash := map[int64]int64{home: account(home, "1", "ASSET", "1000"), abroad: account(abroad, "1", "ASSET", "1000")}
			for _, company := range []int64{home, abroad} {
				post(first, company, cash[company], account(company, "3", "EQUITY", "3000"), "100")
			}
			sales, rent, wear := account(abroad, "4", "REVENUE", "4000"), account(home, "6", "EXPENSE", "6000"), account(home, "19", "ASSET", "1900")
			post(first, abroad, cash[abroad], sales, "10.25")
			post(second, abroad, cash[abroad], sales, "2")
			post(second, home, rent, wear, "30.50") // depreciation, against a contra account
			page := func(report, period string, more ...string) (int, string) {
				path := fmt.Sprintf("/finance/consol/%s?group=%d&period=%s", report, group, period)
				if len(more) > 0 {
					path = fmt.Sprintf("/finance/consol/%s/%s?group=%d&period=%s", report, more[0], group, period)
				}
				w := c.do(http.MethodGet, path, nil, nil)
				return w.Code, w.Body.String()
			}
			for _, report := range []string{"bs", "pl", "tb"} {
				code, body := page(report, codeOf(second))
				require.Equal(t, http.StatusOK, code)
				require.Contains(t, body, "The rates USDIDR for "+codeOf(second)+" are missing", report)
				code, _ = page(report, codeOf(second), "export.csv")
				require.Equal(t, http.StatusBadRequest, code, report)
			}
			f.exec(`INSERT INTO fx_rates(as_of_date,pair,average_rate,closing_rate) SELECT start_date,'USDIDR',2,3 FROM periods WHERE id=ANY($1::bigint[])`, []int64{first, second})

			// Assets: 100 less 30.50 at home, 112.25 dollars abroad at 3.
			code, sheet := page("bs", codeOf(second), "export.csv")
			require.Equal(t, http.StatusOK, code)
			for _, line := range []string{"ASSET,1000,G1000,,436.75", "ASSET,1900,G1900,,-30.50", "EQUITY,3000,G3000,,400.00", "EQUITY,,Laba yang belum dibagikan / Undistributed earnings,,6.25", "Totals,,Assets,,406.25", "Totals,,Liabilities + Equity,,406.25", "Totals,,Balanced,,true", "# Warnings: none"} {
				require.Contains(t, sheet, line)
			}
			_, result := page("pl", codeOf(second), "export.csv")
			for _, line := range []string{"REVENUE,4000,G4000,,4.00", "OPEX,6000,G6000,,30.50", "Totals,,Net Income,,-26.50"} {
				require.Contains(t, result, line, "the month alone, at the average rate")
			}
			_, trial := page("tb", codeOf(second), "export.csv")
			require.Contains(t, trial, "4000,G4000,,-36.75")
			_, body := page("bs", codeOf(first))
			require.Contains(t, body, "430,75", "100 at home and 110.25 dollars")
			for _, text := range []string{"PT Rumah", "Abroad Ltd", "Group" + f.suffix, "at closing rates"} {
				require.Contains(t, body, text)
			}
			require.NotContains(t, body, "Hidden"+f.suffix, "a company of it is not one of the user's")

			// What the group has no account for is said, not left out silently.
			post(second, home, account(home, "7", "EXPENSE", ""), cash[home], "5")
			_, body = page("bs", codeOf(second), "export.csv")
			require.Contains(t, body, "PT Rumah: ")
			require.Contains(t, body, "is not mapped to a group account (5.00)")
			require.Contains(t, body, "Totals,,Balanced,,false")
			problems, err := consol.NewService(consol.NewRepository(f.pool)).Check(t.Context(), group, codeOf(second))
			require.NoError(t, err)
			require.Len(t, problems, 1)
			f.exec(`UPDATE consol_members SET enabled=FALSE WHERE company_id=$1`, abroad)
			_, body = page("tb", codeOf(second), "export.csv")
			require.Contains(t, body, "1000,G1000,95.00,95.00", "one currency has a local amount")
		})
	}
}
