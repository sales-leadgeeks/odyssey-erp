//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestReportsOverTwoFiscalYears: earnings are part of the equity before anybody posts a
// closing journal, and what was posted before the first day is the opening balance.
func TestReportsOverTwoFiscalYears(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		user := f.user("accountant", company, "finance.gl.view", "finance.gl.edit", "org.view", "org.edit", "master.view", "master.edit")
		f.exec(`UPDATE companies SET base_currency='USD' WHERE id=$1`, company)
		c := f.signIn("accountant")
		account := func(code, name, kind string) int64 {
			return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3::account_type,$4) RETURNING id`, code+f.suffix[8:], name, kind, company)
		}
		cash, capital, sales, rent := account("11", "Cash", "ASSET"), account("31", "Capital", "EQUITY"), account("41", "Sales", "REVENUE"), account("51", "Rent", "EXPENSE")
		period := f.id(`SELECT id FROM periods ORDER BY id LIMIT 1`)
		post := func(day string, debit, credit int64, amount string, company int64) {
			entry := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,posted_by) VALUES($1,$2::date,'SUITE',$3::uuid,'x',$4) RETURNING id`, period, day, uuid.NewString(), user)
			f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$4::numeric,0,$5),($1,$3,0,$4::numeric,$5)`, entry, debit, credit, amount, company)
		}
		// The seed has entries without a company, which every company sees, from 2026 on.
		post("2010-03-01", cash, capital, "1000", company)
		post("2010-04-01", cash, sales, "300", company)
		post("2010-05-01", rent, cash, "100.25", company)
		post("2011-01-15", cash, sales, "50", company)
		post("2011-08-01", cash, sales, "7", company)
		// Another company posts to a shared account.
		shared := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Shared','ASSET') RETURNING id`, "12"+f.suffix[8:])
		post("2011-01-16", shared, shared, "999", other)

		row := regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)
		tags := regexp.MustCompile(`<[^>]*>`)
		// read returns the rows of a report as text, without those that are all zero.
		read := func(path string) []string {
			res := c.do(http.MethodGet, path, nil, nil)
			require.Equal(t, http.StatusOK, res.Code, path)
			var rows []string
			for _, found := range row.FindAllStringSubmatch(res.Body.String(), -1) {
				text := strings.Join(strings.Fields(tags.ReplaceAllString(found[1], " ")), " ")
				text = strings.ReplaceAll(strings.ReplaceAll(text, f.suffix[8:], ""), "USD ", "")
				if strings.Contains(text, ",") && strings.ContainsAny(text, "123456789") && regexp.MustCompile(`[1-9][0-9.]*,|,[0-9]*[1-9]`).MatchString(text) {
					rows = append(rows, text)
				}
			}
			return rows
		}
		require.Equal(t, []string{
			"11 — Cash 1.249,75", "Total 1.249,75",
			"31 — Capital 1.000,00", "Laba tahun-tahun lalu / Earnings of earlier years 199,75", "Laba tahun berjalan / Earnings of this year 50,00", "Total 1.249,75",
			"Total aset / Total assets 1.249,75", "Total liabilitas dan ekuitas / Total liabilities and equity 1.249,75",
		}, read("/accounting/balance-sheet?as_of=2011-06-30"))
		require.Contains(t, read("/accounting/balance-sheet?as_of=2010-12-31"), "Laba tahun berjalan / Earnings of this year 199,75")
		trial := read("/accounting/trial-balance?as_of=2011-08-31&from=2011-02-01")
		for _, want := range []string{"11 — Cash 1.249,75 7,00 0,00 1.256,75", "41 — Sales -50,00 0,00 7,00 -57,00", "Laba tahun-tahun lalu / Earnings of earlier years -199,75 0,00 0,00 -199,75", "Total 0,00 7,00 7,00 0,00"} {
			require.Contains(t, trial, want)
		}
		require.Contains(t, read("/accounting/trial-balance?as_of=2011-08-31"), "11 — Cash 1.199,75 57,00 0,00 1.256,75")
		flow := read("/accounting/cash-flow?as_of=2011-08-31")
		require.Contains(t, flow, "Cash at beginning of period 1.199,75")
		require.Contains(t, flow, "Cash at end of period 1.256,75")
		require.Contains(t, flow, "Net Change in Cash 57,00")
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodGet, "/accounting/trial-balance?as_of=2011-08-31&from=2010-12-31", nil, nil).Code)

		// What is dated later than today does not count without a day.
		tomorrow := f.text(`SELECT (CURRENT_DATE+1)::text`)
		now := func() string { return strings.Join(read("/accounting/balance-sheet"), "|") }
		today := now()
		post(tomorrow, cash, sales, "4321", company)
		require.Equal(t, today, now())
		require.Contains(t, strings.Join(read("/accounting/balance-sheet?as_of="+tomorrow), "|"), "11 — Cash 5.577,75")

		// A correction between two expenses is in the lines of the cash flow.
		other = account("52", "Advertising", "EXPENSE")
		post("2009-02-01", rent, cash, "100", company)
		post("2009-02-02", other, rent, "60", company)
		lines := strings.Join(read("/accounting/cash-flow?as_of=2009-02-28"), "|")
		require.Contains(t, lines, "51 - Rent -40,00")
		require.Contains(t, lines, "52 - Advertising -60,00")
		f.exec(`DELETE FROM journal_entries WHERE date BETWEEN '2009-02-01' AND '2009-02-02'`)

		// A company whose year starts in July.
		path := fmt.Sprintf("/masterdata/companies/%d", company)
		form := url.Values{"code": {"A" + f.suffix}, "name": {"A"}, "fiscal_year_start": {"7"}}
		code, page := c.tell(path+"/edit", form)
		require.Equal(t, http.StatusSeeOther, code, page)
		require.Contains(t, c.do(http.MethodGet, path+"/edit", nil, nil).Body.String(), `<option value="7" selected>`)
		sheet := read("/accounting/balance-sheet?as_of=2011-08-31")
		require.Contains(t, sheet, "Laba tahun-tahun lalu / Earnings of earlier years 249,75")
		require.Contains(t, sheet, "Laba tahun berjalan / Earnings of this year 7,00")
		form.Set("fiscal_year_start", "13")
		code, _ = c.tell(path+"/edit", form)
		require.Equal(t, http.StatusBadRequest, code)
		form.Del("fiscal_year_start")
		code, _ = c.tell(path+"/edit", form)
		require.Equal(t, http.StatusSeeOther, code)
		require.EqualValues(t, 7, f.id(`SELECT fiscal_year_start_month FROM companies WHERE id=$1`, company), "a form without the field leaves it")

		// An accountant who closed the years by hand finds nothing twice.
		post("2011-06-30", sales, capital, "350", company)
		before := read("/accounting/cash-flow?as_of=2011-06-29&from=2010-07-01")
		post("2011-06-30", capital, rent, "100.25", company)
		require.Equal(t, before, read("/accounting/cash-flow?as_of=2011-06-30&from=2010-07-01"), "closing a year moves no cash")
		sheet = read("/accounting/balance-sheet?as_of=2011-08-31")
		require.Contains(t, sheet, "31 — Capital 1.249,75")
		require.NotContains(t, strings.Join(sheet, "|"), "Earnings of earlier years")
		require.Contains(t, sheet, "Total liabilitas dan ekuitas / Total liabilities and equity 1.256,75")
	})
}
