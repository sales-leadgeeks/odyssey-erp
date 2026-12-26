//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestAGroupIsSetUpOnItsPages: from two companies to a balanced statement, without the seed and without SQL.
func TestAGroupIsSetUpOnItsPages(t *testing.T) {
	for i, profile := range []string{"v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			home, _, _ := f.company("A")
			abroad, _, _ := f.company("B")
			third, _, _ := f.company("C")
			f.exec(`UPDATE companies SET name='PT Rumah '||$2 WHERE id=$1`, home, f.suffix)
			f.exec(`UPDATE companies SET name='Abroad Ltd '||$2,base_currency='USD' WHERE id=$1`, abroad, f.suffix)
			works := func(name string, companies ...int64) *sweepClient {
				user := f.user(name, companies[0], shared.PermFinanceConsolManage, shared.PermFinanceConsolView, shared.PermFinanceConsolExport, shared.PermOrgEdit)
				for _, company := range companies[1:] {
					f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2 AND company_id=$3`, company, user, companies[0])
				}
				c := f.signIn(name)
				c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(companies[0])}})
				c.do(http.MethodGet, "/finance/consol/groups", nil, nil) // shows the message about it
				return c
			}
			c, partly := works("controller", home, abroad), works("partly", home)
			// This one may set up groups at home, and only looks at the stock abroad.
			half := f.user("half", home, shared.PermFinanceConsolManage, shared.PermFinanceConsolView, shared.PermFinanceConsolExport)
			f.user("clerk", abroad, "inventory.view")
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,$2,id FROM roles WHERE name=$3`, abroad, half, "clerk-"+f.suffix)
			require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE user_id=$1`, half))
			f.user("viewer", home, shared.PermFinanceConsolView)
			require.Equal(t, http.StatusForbidden, f.signIn("viewer").do(http.MethodGet, "/finance/consol/groups", nil, nil).Code)
			ids := func(companies ...int64) (out []string) {
				for _, id := range companies {
					out = append(out, fmt.Sprint(id))
				}
				return out
			}
			press := func(path string, form url.Values, want string) string {
				t.Helper()
				_, said := c.tell(path, form)
				require.Contains(t, said, want)
				return said
			}

			// The books of both companies: one uses codes of its own.
			_, period := f.period(home, 2014, 5+i)
			month := f.text(`SELECT TO_CHAR(start_date,'YYYY-MM') FROM periods WHERE id=$1`, period)
			account := func(company int64, code, name, kind string) int64 {
				return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3::account_type,$4) RETURNING id`, code+f.suffix[12:], name, kind, company)
			}
			post := func(company, debit, credit int64, amount string) {
				entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo) SELECT id,end_date,'SUITE',$2::uuid,'x' FROM periods WHERE id=$1 RETURNING id`, period, uuid.NewString())
				f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$4::numeric,0,$5),($1,$3,0,$4::numeric,$5)`, entry, debit, credit, amount, company)
			}
			cash, capital := account(home, "G1", "Kas", "ASSET"), account(home, "G3", "Modal", "EQUITY")
			money, stake, sales := account(abroad, "G1", "Cash", "ASSET"), account(abroad, "X3", "Capital", "EQUITY"), account(abroad, "X4", "Sales", "REVENUE")
			post(home, cash, capital, "1000")
			post(abroad, money, stake, "10")
			post(abroad, money, sales, "2")

			const groups = "/finance/consol/groups"
			name := "Grup " + f.suffix
			press(groups, url.Values{"name": {name}, "currency": {"IDR"}, "company_id": ids(abroad)}, "active company has to be in the group")
			press(groups, url.Values{"name": {name}, "currency": {"IDR"}, "company_id": ids(home, third)}, "not a member")
			press(groups, url.Values{"name": {name}, "currency": {"rupiah"}, "company_id": ids(home)}, "three letters")
			said := press(groups, url.Values{"name": {name}, "currency": {"idr"}, "company_id": ids(home, abroad)}, "The group is made")
			group := f.id(`SELECT id FROM consol_groups WHERE name=$1`, name)
			page := fmt.Sprintf("%s/%d", groups, group)
			require.Contains(t, said, "accounts not mapped")
			press(groups, url.Values{"name": {name}, "currency": {"IDR"}, "company_id": ids(home)}, "This name cannot be used")

			// It is for those who work in all of its companies.
			require.NotContains(t, partly.do(http.MethodGet, groups, nil, nil).Body.String(), name)
			for _, path := range []string{"", "/accounts", "/copy", "/match", "/map"} {
				require.Equal(t, http.StatusNotFound, partly.do(http.MethodPost, page+path, url.Values{"name": {"x"}, "currency": {"IDR"}, "company_id": ids(home), "code": {"x"}, "type": {"ASSET"}}, nil).Code, path)
			}
			require.Equal(t, http.StatusNotFound, partly.do(http.MethodGet, page, nil, nil).Code)
			other := f.signIn("half")
			other.tell("/company/select", url.Values{"company_id": {fmt.Sprint(home)}})
			require.NotContains(t, other.do(http.MethodGet, groups, nil, nil).Body.String(), "Abroad Ltd")
			_, said = other.tell(groups, url.Values{"name": {"Other " + f.suffix}, "currency": {"IDR"}, "company_id": ids(home, abroad)})
			require.Contains(t, said, "not a member", "a group opens the books of its companies")
			require.Equal(t, http.StatusNotFound, other.do(http.MethodGet, page, nil, nil).Code)
			require.Equal(t, http.StatusForbidden, other.do(http.MethodPost, "/finance/consol/rates", url.Values{"month": {month}, "pair": {"USDIDR"}, "average": {"1"}, "closing": {"1"}}, nil).Code, "all companies use the rates")
			// While somebody works in another company, the group is not there.
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE company_id=$2 AND user_id=(SELECT id FROM users WHERE email=$3)`, third, home, f.email("controller"))
			c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(third)}})
			require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, page+"/copy", url.Values{"company_id": ids(home)}, nil).Code)
			c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(home)}})
			c.do(http.MethodGet, groups, nil, nil)

			// The accounts of home are the accounts of the group; those abroad that have the same code follow by themselves.
			press(page+"/copy", url.Values{"company_id": ids(home)}, "accounts added")
			press(page+"/copy", url.Values{"company_id": ids(third)}, "not a member")
			press(page+"/match", url.Values{"company_id": ids(abroad)}, "accounts mapped")
			of := func(code string) string { return code + f.suffix[12:] }
			account = func(_ int64, code, _, _ string) int64 {
				return f.id(`SELECT id FROM consol_group_accounts WHERE group_id=$1 AND code=$2`, group, code+f.suffix[12:])
			}
			abroads := fmt.Sprintf("%s?member=%d&search=%s", page, abroad, "X")
			require.Contains(t, c.do(http.MethodGet, abroads, nil, nil).Body.String(), fmt.Sprintf(`name="local_%d"`, stake))
			local := func(id int64) string { return fmt.Sprintf("local_%d", id) }
			press(page+"/map", url.Values{"company_id": ids(abroad), local(stake): {of("G1")}, local(money): {of("G1")}}, "1 saved, 1 not")
			press(page+"/map", url.Values{"company_id": ids(abroad), local(capital): {of("G3")}}, "0 saved, 1 not")
			press(page+"/accounts", url.Values{"code": {"G4" + f.suffix[12:]}, "name": {"Penjualan"}, "type": {"REVENUE"}}, "The account is added")
			press(page+"/accounts", url.Values{"code": {"G4" + f.suffix[12:]}, "name": {"Penjualan"}, "type": {"REVENUE"}}, "with this code already")
			press(page+"/map", url.Values{"company_id": ids(abroad), local(stake): {of("G3")}, local(sales): {of("G4")}}, "The mapping is saved")
			require.NotContains(t, c.do(http.MethodGet, abroads, nil, nil).Body.String(), fmt.Sprintf(`name="local_%d"`, stake))
			// A colleague had the list open since before that, and leaves alone what others have mapped.
			press(page+"/map", url.Values{"company_id": ids(abroad), local(stake): {""}, fmt.Sprintf("was_%d", stake): {""}}, "The mapping is saved")
			require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM account_map WHERE group_id=$1 AND local_account_id=$2`, group, stake))
			press(fmt.Sprintf("%s/accounts/%d", page, account(0, "G4", "", "")), url.Values{"remove": {"1"}}, "still in use")
			press(fmt.Sprintf("%s/accounts/%d", page, account(0, "G4", "", "")), url.Values{"name": {"Penjualan bersih"}}, "Penjualan bersih")

			// The daily rates of the month propose what is missing; the proposal counts when somebody saves it.
			sheet := func() string {
				return c.do(http.MethodGet, fmt.Sprintf("/finance/consol/bs/export.csv?group=%d&period=%s", group, month), nil, nil).Body.String()
			}
			require.Contains(t, sheet(), "USDIDR")
			f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD' AND TO_CHAR(rate_date,'YYYY-MM')=$1`, month)
			f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',($1||'-01')::date,100,'BANK'),('IDR','USD',($1||'-02')::date,999,'BANK'),('IDR','USD',($1||'-02')::date,300,'MANUAL')`, month)
			f.exec(`DELETE FROM fx_rates WHERE TO_CHAR(as_of_date,'YYYY-MM')=$1`, month)
			f.exec(`INSERT INTO fx_rates(as_of_date,pair,average_rate,closing_rate) VALUES(($1||'-01')::date,'IDRUSD',0.005,0.004)`, month) // too coarse
			rates := "/finance/consol/rates?month=" + month
			proposed := c.do(http.MethodGet, rates, nil, nil).Body.String()
			for _, text := range []string{`value="USDIDR"`, `value="200"`, `value="300"`, "Not saved yet"} {
				require.Contains(t, proposed, text)
			}
			require.NotContains(t, proposed, "IDRUSD")
			save := url.Values{"month": {month}, "pair": {"USDIDR"}, "average": {"200"}, "closing": {"0"}}
			press("/finance/consol/rates", save, "above zero")
			save.Set("closing", "1.000,5")
			press("/finance/consol/rates", save, "as numbers")
			save.Set("closing", "300")
			press("/finance/consol/rates", url.Values{"month": {month}, "pair": {"EURIDR"}, "average": {"1"}, "closing": {"1"}}, "None of your groups uses the pair")
			save.Set("was_USDIDR", " ")
			require.NotContains(t, press("/finance/consol/rates", save, "The rates are saved"), "Not saved yet")
			press("/finance/consol/rates", url.Values{"month": {month}, "pair": {"USDIDR"}, "average": {"210"}, "closing": {"310"}, "was_USDIDR": {" "}}, "has been changed since you opened the page")

			// 1000 at home, and 12 dollars abroad at 300.
			for _, line := range []string{"ASSET,G1" + f.suffix[12:] + ",Kas,,4600.00", "Totals,,Balanced,,true", "# Warnings: none"} {
				require.Contains(t, sheet(), line)
			}
			other.do(http.MethodGet, groups, nil, nil)
			for _, path := range []string{"bs", "pl", "tb"} {
				for _, form := range []string{"", "/export.csv"} {
					require.Equal(t, http.StatusNotFound, other.do(http.MethodGet, fmt.Sprintf("/finance/consol/%s%s?group=%d&period=%s", path, form, group, month), nil, nil).Code, "the books of a company in which they see the stock only: "+path+form)
				}
			}
			require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/consol/pl/export.csv?group=%d&period=%s", group, month), nil, nil).Body.String(), "Penjualan bersih,,400.00", "two dollars at the average rate")

			// A company that leaves takes its figures along, and has its mapping when it comes back.
			press(page, url.Values{"name": {name}, "currency": {"IDR"}, "company_id": ids(home)}, "Saved")
			require.Contains(t, sheet(), ",Kas,1000.00,1000.00")
			press(page, url.Values{"name": {name}, "currency": {"IDR"}, "company_id": ids(home, abroad)}, "Saved")
			require.Contains(t, sheet(), ",Kas,,4600.00")
			require.Equal(t, "controller", f.text(`SELECT SPLIT_PART(u.name,'-',1) FROM audit_logs l JOIN users u ON u.id=l.actor_id WHERE l.entity='consol_rate' AND l.entity_id=$1 ORDER BY l.id DESC LIMIT 1`, month+" USDIDR"))
			require.EqualValues(t, 11, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='consol_group' AND entity_id=$1`, fmt.Sprint(group)))
		})
	}
}

// TestCoreShowsConsolidatedFigures: in v0.10-core a role counts in every company, so whoever works in all companies of a
// group sees its figures, as before.
func TestCoreShowsConsolidatedFigures(t *testing.T) {
	for profile, want := range map[string]int{"v0.10-core": http.StatusOK, "full": http.StatusNotFound} {
		f := newHTTPSuiteFor(t, profile)
		home, _, _ := f.company("A")
		abroad, _, _ := f.company("B")
		user := f.user("controller", home, shared.PermFinanceConsolView)
		f.user("clerk", abroad, "inventory.view")
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,$2,id FROM roles WHERE name=$3`, abroad, user, "clerk-"+f.suffix)
		group := f.id(`INSERT INTO consol_groups(name,reporting_currency) VALUES($1,'IDR') RETURNING id`, f.suffix)
		f.exec(`INSERT INTO consol_members(group_id,company_id) VALUES($1,$2),($1,$3)`, group, home, abroad)
		c := f.signIn("controller")
		c.tell("/company/select", url.Values{"company_id": {fmt.Sprint(home)}})
		month := f.text(`SELECT TO_CHAR(MAX(start_date),'YYYY-MM') FROM periods WHERE start_date<=CURRENT_DATE`)
		require.Equal(t, want, c.do(http.MethodGet, fmt.Sprintf("/finance/consol/bs?group=%d&period=%s", group, month), nil, nil).Code, profile)
	}
}
