//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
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
			paper := newPrinter(t)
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
			codeOf := func(period int64) string {
				return f.text(`SELECT TO_CHAR(start_date,'YYYY-MM') FROM periods WHERE id=$1`, period)
			}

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
			for report, amounts := range map[string][]string{"bs": {"G1000", "436.75", "406.25"}, "pl": {"G6000", "30.50", "-26.50"}, "tb": {"G4000", "-36.75"}} {
				code, pdf := page(report, codeOf(second), "pdf")
				require.Equal(t, http.StatusOK, code, report)
				require.Contains(t, pdf, "%PDF-")
				for _, text := range append(amounts, "Group"+f.suffix, codeOf(second)) {
					require.Contains(t, paper.page, text, report)
				}
			}
			paper.down = true
			code, _ = page("bs", codeOf(second), "pdf")
			require.Equal(t, http.StatusBadGateway, code)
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
			require.Len(t, problems, 1, "%v", problems)
			f.exec(`UPDATE consol_members SET enabled=FALSE WHERE company_id=$1`, abroad)
			_, body = page("tb", codeOf(second), "export.csv")
			require.Contains(t, body, "1000,G1000,95.00,95.00", "one currency has a local amount")
		})
	}
}

// TestAnEliminationIsForGroupsOfBothCompanies: Alpha is in a group with Beta and in one
// with Gamma, and lent money to Beta.
func TestAnEliminationIsForGroupsOfBothCompanies(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	alpha, _, _ := f.company("A")
	beta, _, _ := f.company("B")
	gamma, _, _ := f.company("C")
	dollar, _, _ := f.company("D")
	f.exec(`UPDATE companies SET base_currency='USD' WHERE id=$1`, dollar)
	user := f.user("controller", alpha, shared.PermFinanceConsolView, shared.PermFinanceConsolManage, shared.PermFinanceConsolExport)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT c,user_id,role_id FROM rbac_user_role_assignments, UNNEST($1::bigint[]) c WHERE user_id=$2`, []int64{beta, gamma, dollar}, user)
	c := f.signIn("controller")
	c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(alpha)}})
	period, ledger := f.period(alpha, 2011, 7)
	month := f.text(`SELECT TO_CHAR(start_date,'YYYY-MM') FROM periods WHERE id=$1`, ledger)
	account := func(company int64, kind string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3::account_type,$4) RETURNING id`, fmt.Sprint(kind[:2], company, f.suffix[12:]), kind, kind, company)
	}
	accounts := map[int64][2]int64{} // what a company has, and what it owes
	for _, company := range []int64{alpha, beta, gamma, dollar} {
		accounts[company] = [2]int64{account(company, "ASSET"), account(company, "LIABILITY")}
		entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) VALUES($1,'2011-07-05','SUITE',$2::uuid,'x',$3) RETURNING id`, ledger, uuid.NewString(), company)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,1000,0,$4),($1,$3,0,1000,$4)`, entry, accounts[company][0], accounts[company][1], company)
	}
	group := func(members ...int64) int64 {
		id := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, fmt.Sprint("G", members, f.suffix))
		for side, kind := range []string{"ASSET", "LIABILITY"} {
			target := f.id(`INSERT INTO consol_group_accounts(group_id,code,name,type) VALUES($1,$2,$2,$3::account_type) RETURNING id`, id, kind, kind)
			for _, member := range members {
				f.exec(`INSERT INTO consol_members(group_id,company_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, id, member)
				f.exec(`INSERT INTO account_map(group_id,company_id,local_account_id,group_account_id) VALUES($1,$2,$3,$4)`, id, member, accounts[member][side], target)
			}
		}
		return id
	}
	ab, ac := group(alpha, beta), group(alpha, gamma)
	sheet := func(group int64, entities string) string {
		body := c.do(http.MethodGet, fmt.Sprintf("/finance/consol/bs/export.csv?group=%d&period=%s&entities=%s", group, month, entities), nil, nil).Body.String()
		value := func(name string) string {
			_, rest, _ := strings.Cut(body, "Totals,,"+name+",,")
			rest, _, _ = strings.Cut(rest, "\r\n")
			return rest
		}
		return value("Assets") + " " + value("Liabilities + Equity") + " " + value("Balanced")
	}
	rule := func(target int64) string {
		_, page := c.tell("/eliminations/rules", url.Values{"name": {fmt.Sprint("Loan ", target, f.suffix)}, "source_company_id": {fmt.Sprint(alpha)}, "target_company_id": {fmt.Sprint(target)},
			"account_src": {f.text(`SELECT code FROM accounts WHERE id=$1`, accounts[alpha][0])}, "account_tgt": {f.text(`SELECT code FROM accounts WHERE id=$1`, accounts[target][1])}})
		return page
	}
	run := func(action string) string {
		_, page := c.tell("/eliminations/runs/"+f.text(`SELECT MAX(id)::text FROM elimination_runs`)+"/"+action, nil)
		return page
	}
	eliminate := func(target int64) string {
		_, page := c.tell("/eliminations/runs", url.Values{"period_id": {fmt.Sprint(period)}, "rule_id": {f.text(`SELECT id::text FROM elimination_rules WHERE target_company_id=$1`, target)}})
		require.Contains(t, page, "Run created")
		return run("simulate")
	}
	require.Equal(t, "2000.00 2000.00 true", sheet(ab, ""))
	require.Contains(t, rule(beta), "Rule created")
	require.Contains(t, eliminate(beta), "Simulation updated")
	// Somebody posts in between: another amount than the one that was looked at.
	entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) VALUES($1,'2011-07-06','SUITE',$2::uuid,'x',$3) RETURNING id`, ledger, uuid.NewString(), beta)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,400,0,$4),($1,$3,0,400,$4)`, entry, accounts[beta][1], accounts[beta][0], beta)
	require.Contains(t, run("post"), "The balances have changed since the simulation")
	f.exec(`DELETE FROM journal_entries WHERE id=$1`, entry)
	// Both sides have turned round: the amount is the same, and the entry would be its opposite.
	var turned []int64
	for _, company := range []int64{alpha, beta} {
		id := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,company_id) VALUES($1,'2011-07-06','SUITE',$2::uuid,'x',$3) RETURNING id`, ledger, uuid.NewString(), company)
		f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,2000,0,$4),($1,$3,0,2000,$4)`, id, accounts[company][1], accounts[company][0], company)
		turned = append(turned, id)
	}
	require.Contains(t, run("post"), "The balances have changed since the simulation")
	f.exec(`DELETE FROM journal_entries WHERE id=ANY($1::bigint[])`, turned)
	require.Contains(t, run("post"), "Journal posted")
	require.Contains(t, run("post"), "not in the right state")
	require.Contains(t, run("simulate"), "not in the right state", "it stays posted")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM journal_entries WHERE source_module='ELIMINATIONS' AND period_id=$1`, ledger))
	require.Equal(t, "1000.00 1000.00 true", sheet(ab, ""), "between its two members")
	require.Equal(t, "2000.00 2000.00 true", sheet(ac, ""), "Beta is not in this group")
	require.Equal(t, "1000.00 1000.00 true", sheet(ab, fmt.Sprint(alpha)), "Alpha alone")
	f.exec(`UPDATE consol_members SET enabled=FALSE WHERE group_id=$1 AND company_id=$2`, ab, beta)
	require.Equal(t, "1000.00 1000.00 true", sheet(ab, ""), "Beta has left the group")

	f.exec(`UPDATE consol_members SET enabled=TRUE WHERE group_id=$1`, ab)
	require.Contains(t, eliminate(beta), "Simulation updated")
	require.Contains(t, run("post"), "not in the right state", "nothing is left to eliminate")
	f.exec(`DELETE FROM elimination_runs WHERE id=(SELECT MAX(id) FROM elimination_runs)`)
	require.Contains(t, run("reverse"), "The elimination journal was reversed")
	require.Equal(t, "2000.00 2000.00 true", sheet(ab, ""), "both are there again")
	require.Contains(t, run("reverse"), "not in the right state")
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='elimination_run' AND company_id=$1`, alpha))

	// What Alpha lent is set against Beta by one rule and against Gamma by another, and both
	// are posted at the same time. It is only there once.
	require.Contains(t, rule(gamma), "Rule created")
	require.Contains(t, eliminate(beta), "Simulation updated")
	require.Contains(t, eliminate(gamma), "Simulation updated")
	latest := f.id(`SELECT MAX(id) FROM elimination_runs`)
	busy, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = busy.Rollback(context.Background()) }()
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, alpha)
	require.NoError(t, err)
	var both sync.WaitGroup
	for _, id := range []int64{latest - 1, latest} {
		client := f.signIn("controller")
		client.tell("/company/select", url.Values{"company_id": {fmt.Sprint(alpha)}})
		both.Go(func() { client.do(http.MethodPost, fmt.Sprintf("/eliminations/runs/%d/post", id), nil, nil) })
	}
	f.waitForLock()
	require.NoError(t, busy.Rollback(t.Context()))
	both.Wait()
	require.Equal(t, "POSTED,SIMULATED", f.text(`SELECT STRING_AGG(status::text,',' ORDER BY status::text) FROM elimination_runs WHERE id>=$1`, latest-1))
	require.EqualValues(t, 0, f.balance(accounts[alpha][0]))
	f.exec(`UPDATE elimination_runs SET status='FAILED' WHERE id>=$1 AND status='SIMULATED'`, latest-1)
	f.exec(`DELETE FROM elimination_rules WHERE target_company_id=$1 AND NOT EXISTS (SELECT 1 FROM elimination_runs r WHERE r.rule_id=elimination_rules.id)`, gamma)

	// 1000 dollars are not 1000 rupiah.
	require.Contains(t, rule(dollar), "different currencies")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM elimination_rules WHERE target_company_id=$1`, dollar))
	f.exec(`UPDATE companies SET base_currency='IDR' WHERE id=$1`, dollar)
	require.Contains(t, rule(dollar), "Rule created")
	f.exec(`UPDATE companies SET base_currency='USD' WHERE id=$1`, dollar)
	before := f.id(`SELECT MAX(id) FROM journal_entries`)
	require.Contains(t, eliminate(dollar), "different currencies")
	require.Equal(t, before, f.id(`SELECT MAX(id) FROM journal_entries`))
}
