//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// books are the ledger of a company with months around today.
type ledgerBooks struct {
	*httpSuite
	company                  int64
	rent, tax, bank, foreign int64
	clerk                    *sweepClient
}

func newLedgerBooks(t *testing.T, f *httpSuite) *ledgerBooks {
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	b := &ledgerBooks{httpSuite: f, company: company}
	f.exec(`INSERT INTO periods(code,start_date,end_date) SELECT TO_CHAR(m,'YYYY-MM'),m::date,(m+INTERVAL '1 month - 1 day')::date FROM generate_series(DATE_TRUNC('month',CURRENT_DATE)-INTERVAL '3 months',DATE_TRUNC('month',CURRENT_DATE),'1 month') m ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'OPEN' FROM periods WHERE end_date>=DATE_TRUNC('month',CURRENT_DATE)-INTERVAL '3 months' AND start_date<=CURRENT_DATE`, company)
	account := func(key, kind string, of any) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$2,$3,$4) RETURNING id`, key+f.suffix[8:], "Akun "+key, kind, of)
	}
	b.rent, b.tax, b.bank, b.foreign = account("RENT", "EXPENSE", company), account("TAX", "ASSET", company), account("BANK", "ASSET", company), account("FAR", "ASSET", other)
	f.user("clerk", company, "finance.gl.view", "finance.gl.edit")
	b.clerk = f.signIn("clerk")
	return b
}

// entry is what the page sends: triples of account, debit and credit.
func entry(day, memo string, lines ...any) url.Values {
	form := url.Values{"date": {day}, "memo": {memo}}
	for i := 0; i < len(lines); i += 3 {
		for j, field := range []string{"account_id", "debit", "credit"} {
			form.Add(field, fmt.Sprint(lines[i+j]))
		}
		form.Add("department_id", "")
		form.Add("cost_center_id", "")
	}
	return form
}

func (b *ledgerBooks) entries() string {
	return b.text(`SELECT COALESCE(STRING_AGG(x.s,'; ' ORDER BY x.id),'none') FROM (SELECT e.id,TO_CHAR(e.date,'YYYY-MM-DD')||' '||p.code||' '||e.status||' '||STRING_AGG(LEFT(a.name,9)||' '||TRIM_SCALE(l.debit-l.credit),', ' ORDER BY l.id) AS s
		FROM journal_entries e JOIN periods p ON p.id=e.period_id JOIN journal_lines l ON l.je_id=e.id JOIN accounts a ON a.id=l.account_id WHERE e.company_id=$1 GROUP BY e.id,p.code) x`, b.company)
}

// TestAManualJournalHasManyLines, stays on the page when it cannot be posted, and shows names.
func TestAManualJournalHasManyLines(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			b := newLedgerBooks(t, newHTTPSuiteFor(t, profile))
			const path = "/accounting/journals"
			today := shared.BusinessToday().Format(time.DateOnly)
			for name, c := range map[string]struct {
				form url.Values
				says string
			}{
				"not balanced":          {entry(today, "Sewa <b>", b.rent, "100.10", "", b.bank, "", "100"), "Debit and credit are not equal"},
				"no number":             {entry(today, "x", b.rent, "1.000,5", "", b.bank, "", "1000.5"), "debit and credit must be plain numbers"},
				"no account":            {entry(today, "x", b.rent, "10", "", "", "", "10"), "Line 2: choose an account"},
				"of another company":    {entry(today, "x", b.rent, "10", "", b.foreign, "", "10"), "company"},
				"both":                  {entry(today, "x", b.rent, "10", "10", b.bank, "", "10"), "Line 1: enter an amount above zero"},
				"negative":              {entry(today, "x", b.rent, "-10", "", b.bank, "", "-10"), "Line 1: enter an amount above zero"},
				"a day without a month": {entry("2199-01-01", "x", b.rent, "10", "", b.bank, "", "10"), "no accounting period for this day"},
				"no day":                {entry("31-12", "x", b.rent, "10", "", b.bank, "", "10"), ""},
				"too much":              {entry(today, "x", b.rent, "1000000000000", "", b.bank, "", "1000000000000"), "Line 1: the amount is too large"},
				"nothing":               {entry(today, "x"), "at least two lines"},
			} {
				w := b.clerk.do(http.MethodPost, path, c.form, nil)
				require.Equal(t, http.StatusBadRequest, w.Code, name)
				require.Contains(t, w.Body.String(), c.says, name)
				require.NotContains(t, w.Body.String(), "unexpected error", name)
				if len(c.form["debit"]) > 0 && name != "of another company" { // that is no mistake of typing
					require.Contains(t, w.Body.String(), `name="debit" inputmode="decimal" autocomplete="off" aria-label="Debit" value="`+c.form["debit"][0]+`"`, "what was typed stays")
				}
			}
			require.Equal(t, "none", b.entries())

			w := b.clerk.do(http.MethodPost, path, entry(today, "Sewa / Rent", b.rent, "100.10", "", b.tax, "11.01", "", "", "", "", b.bank, "0", "111.11"), nil)
			require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
			require.Equal(t, today+" "+today[:7]+" POSTED Akun RENT 100.1, Akun TAX 11.01, Akun BANK -111.11", b.entries())
			shown := page(b.clerk, w.Header().Get("Location"))
			for _, want := range []string{"Akun RENT", "Akun TAX", "Akun BANK", "clerk"} {
				require.Contains(t, shown, want)
			}
			require.Equal(t, profile != "v0.10-core", strings.Contains(shown, "Repeat every month"))

			// A month that is closed except for corrections takes one, and says so.
			b.exec(`UPDATE accounting_periods SET status='SOFT_CLOSED' WHERE company_id=$1 AND end_date=(SELECT MAX(end_date) FROM accounting_periods WHERE company_id=$1)`, b.company)
			require.Contains(t, does(b.clerk, path, entry(today, "x", b.rent, "1", "", b.bank, "", "1")), "closed except for corrections")
		})
	}
}

// TestAJournalComesAgainEveryMonth, and somebody posts each month once.
func TestAJournalComesAgainEveryMonth(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		b := newLedgerBooks(t, f)
		f.user("viewer", b.company, "finance.gl.view")
		stranger, _, _ := f.company("C")
		f.user("stranger", stranger, "finance.gl.view", "finance.gl.edit")
		const path = "/accounting/journals"
		first := shared.BusinessToday().AddDate(0, 0, 1-shared.BusinessToday().Day())
		month := func(back int) time.Time { return first.AddDate(0, -back, 0) }
		last := func(m time.Time) string { return m.AddDate(0, 1, -1).Format(time.DateOnly) }
		open := func(m time.Time) string {
			return fmt.Sprintf("%s/new?repeat=%d&month=%s", path, f.id(`SELECT id FROM journal_repeats WHERE company_id=$1`, b.company), m.Format("2006-01"))
		}
		says := func(c *sweepClient, at string, form url.Values, want string) {
			t.Helper()
			require.Contains(t, does(c, at, form), want)
		}
		w := b.clerk.do(http.MethodPost, path, entry(last(month(3)), "Sewa", b.rent, "100", "", b.bank, "", "100"), nil)
		require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
		posted := w.Header().Get("Location")

		terms := url.Values{"name": {"Sewa <kantor>"}, "day": {"31"}}
		require.Equal(t, http.StatusForbidden, f.signIn("viewer").do(http.MethodPost, posted+"/repeat", terms, nil).Code)
		require.Equal(t, http.StatusNotFound, f.signIn("stranger").do(http.MethodPost, posted+"/repeat", terms, nil).Code)
		says(b.clerk, posted+"/repeat", url.Values{"name": {"x"}, "day": {"32"}}, "between 1 and 31")
		says(b.clerk, posted+"/repeat", url.Values{"name": {" "}, "day": {"1"}}, "Give it a name")
		says(b.clerk, posted+"/repeat", url.Values{"name": {"x"}, "day": {"1"}, "last_month": {"1999-01"}}, "before the first one")
		says(b.clerk, posted+"/repeat", terms, "comes again every month")
		says(b.clerk, posted+"/repeat", terms, "is repeated already")

		// The months since then wait, this one only when its last day has come.
		waits := func() string {
			return f.text(`SELECT COALESCE(STRING_AGG(day::text,' ' ORDER BY day),'none') FROM v_journal_repeats_due WHERE company_id=$1 AND month<DATE_TRUNC('month',CURRENT_DATE)`, b.company)
		}
		require.Equal(t, last(month(2))+" "+last(month(1)), waits())
		list := page(b.clerk, path+"/repeating")
		require.Contains(t, list, "Sewa &lt;kantor&gt;")
		require.Contains(t, list, "month="+month(2).Format("2006-01"))
		require.NotContains(t, page(f.signIn("stranger"), path+"/repeating"), "kantor")
		require.Equal(t, http.StatusNotFound, f.signIn("stranger").do(http.MethodGet, open(month(2)), nil, nil).Code)

		// Somebody changes the amounts, for this month and the next.
		form, found := formTo(t, page(b.clerk, open(month(2))), path)
		require.True(t, found)
		require.Equal(t, []string{last(month(2)), "Sewa", "100.00"}, []string{form.Get("date"), form.Get("memo"), form["debit"][0]})
		form["debit"][0], form["credit"][1] = "120", "120"
		form.Set("remember", "1")
		form.Set("date", last(month(1)))
		says(b.clerk, path, form, "has to be in the month that is due")
		form.Set("date", last(month(2)))
		require.Equal(t, http.StatusBadRequest, f.signIn("stranger").do(http.MethodPost, path, form, nil).Code)
		f.atOnce("clerk", path, form)
		one := last(month(3)) + " " + month(3).Format("2006-01") + " POSTED Akun RENT 100, Akun BANK -100; "
		two := last(month(2)) + " " + month(2).Format("2006-01") + " POSTED Akun RENT 120, Akun BANK -120"
		require.Equal(t, one+two, b.entries(), "once")
		require.Equal(t, last(month(1)), waits())
		says(b.clerk, path, form, "done already")
		form, _ = formTo(t, page(b.clerk, open(month(1))), path)
		require.Equal(t, "120.00", form["debit"][0])

		// Voided, it waits again; reversed, it does not.
		second := fmt.Sprintf("%s/%d", path, f.id(`SELECT MAX(id) FROM journal_entries WHERE company_id=$1`, b.company))
		require.Contains(t, page(b.clerk, second), "Sewa &lt;kantor&gt;")
		b.clerk.tell(second+"/void", url.Values{"reason": {"wrong"}})
		require.Equal(t, last(month(2))+" "+last(month(1)), waits())
		form, _ = formTo(t, page(b.clerk, open(month(2))), path)
		require.Equal(t, http.StatusSeeOther, b.clerk.do(http.MethodPost, path, form, nil).Code)
		again := fmt.Sprintf("%s/%d", path, f.id(`SELECT MAX(id) FROM journal_entries WHERE company_id=$1`, b.company))
		b.clerk.tell(again+"/reverse", url.Values{"memo": {"x"}})
		require.Equal(t, last(month(1)), waits())

		// A month that is skipped, a closed one, and the end.
		at := fmt.Sprintf("%s/repeating/%d", path, f.id(`SELECT id FROM journal_repeats WHERE company_id=$1`, b.company))
		previous := url.Values{"month": {month(1).Format("2006-01")}, "reason": {"free this month"}}
		for name, want := range map[string]int{"viewer": http.StatusForbidden, "stranger": http.StatusNotFound} {
			for _, step := range []string{"", "/skip", "/stop", "/resume"} {
				require.Equal(t, want, f.signIn(name).do(http.MethodPost, at+step, url.Values{"month": previous["month"], "reason": {"x"}, "name": {"x"}, "day": {"1"}}, nil).Code, name+step)
			}
		}
		says(b.clerk, at+"/stop", nil, "was stopped")
		require.Equal(t, "none", waits())
		says(b.clerk, at+"/resume", nil, "goes on")
		require.Equal(t, last(month(1)), waits())
		says(b.clerk, at+"/stop", nil, "was stopped")
		f.exec(`UPDATE journal_repeats SET stopped_at=NOW()-INTERVAL '70 days' WHERE company_id=$1`, b.company) // so nothing waits for last month
		says(b.clerk, at+"/resume", nil, "goes on")
		require.Equal(t, "none", waits())
		f.exec(`DELETE FROM journal_repeat_months WHERE company_id=$1 AND month=$2::date`, b.company, month(1).Format(time.DateOnly))
		says(b.clerk, at, url.Values{"name": {"Sewa"}, "day": {"5"}, "last_month": {month(1).Format("2006-01")}}, "were saved")
		require.Equal(t, month(1).AddDate(0, 0, 4).Format(time.DateOnly), waits())
		f.exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE company_id=$1 AND start_date=$2::date`, b.company, month(1).Format(time.DateOnly))
		before := b.entries()
		form, _ = formTo(t, page(b.clerk, open(month(1))), path)
		require.Equal(t, http.StatusBadRequest, b.clerk.do(http.MethodPost, path, form, nil).Code)
		require.Equal(t, before, b.entries())
		says(b.clerk, at+"/skip", url.Values{"month": previous["month"], "reason": {" "}}, "Write the reason")
		says(b.clerk, at+"/skip", previous, "was skipped")
		says(b.clerk, at+"/skip", previous, "done already")
		require.Equal(t, "0", f.text(`SELECT COUNT(*)::text FROM v_journal_repeats_due WHERE company_id=$1`, b.company), "nor this month, as the last one was before")
	})
}
