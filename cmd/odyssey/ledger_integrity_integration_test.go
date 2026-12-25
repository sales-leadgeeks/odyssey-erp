//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/integrity"
	closing "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

type sentNotices []notifications.Message

func (s *sentNotices) Dispatch(_ context.Context, m notifications.Message) error {
	*s = append(*s, m)
	return nil
}

// TestLedgerIntegrity: entries that came past the ledger are found, those who close the periods of the
// company are told, and the month cannot be closed until somebody has dealt with them.
func TestLedgerIntegrity(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	controller := f.user("controller", company, "finance.period.close")
	f.user("clerk", company, "finance.gl.view")
	f.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '90 days',valid_to=NOW()-INTERVAL '60 days' WHERE user_id=$1`, f.user("former", company, "finance.period.close"))
	f.user("stranger", other, "finance.period.close")
	period, ledger := f.period(company, 2093, 1)
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, "7"+f.suffix[8:])
	entry := func(day string, lines ...any) string {
		id := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,company_id,posted_by,posted_at) VALUES($1,$2,'X',gen_random_uuid(),$3,$4,'2093-02-01') RETURNING id`, ledger, day, company, controller)
		for i := 0; i < len(lines); i += 3 {
			f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,$3,$4,$5)`, id, account, lines[i], lines[i+1], lines[i+2])
		}
		return f.text(`SELECT number::text FROM journal_entries WHERE id=$1`, id)
	}
	entry("2093-01-10", 5, 0, company, 0, 5, company)
	unbalanced := entry("2093-01-11", 5, 0, company, 0, 4, company)
	empty := entry("2093-01-12")
	foreign := entry("2093-01-13", 5, 0, company, 0, 5, other)
	outside := entry("2093-02-13", 5, 0, company, 0, 5, company)

	found, err := integrity.Check(t.Context(), f.pool, company, ledger)
	require.NoError(t, err)
	months := []string{f.text(`SELECT code FROM periods WHERE id=$1`, ledger)}
	require.Equal(t, []integrity.Problem{{CompanyID: company, Kind: "UNBALANCED", Entries: 1, Numbers: []string{unbalanced}, Months: months}, {CompanyID: company, Kind: "EMPTY", Entries: 1, Numbers: []string{empty}, Months: months},
		{CompanyID: company, Kind: "FOREIGN", Entries: 1, Numbers: []string{foreign}, Months: months}, {CompanyID: company, Kind: "OUTSIDE", Entries: 1, Numbers: []string{outside}, Months: months}}, found)

	var notices sentNotices
	total, err := integrity.Watch(t.Context(), f.pool, &notices, time.Date(2093, 2, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.GreaterOrEqual(t, total, int64(4))
	mine := sentNotices{}
	for _, m := range notices {
		require.NotEqual(t, f.id(`SELECT id FROM users WHERE email=$1`, f.email("clerk")), m.RecipientID)
		require.NotEqual(t, f.id(`SELECT id FROM users WHERE email=$1`, f.email("stranger")), m.RecipientID)
		require.NotEqual(t, f.id(`SELECT id FROM users WHERE email=$1`, f.email("former")), m.RecipientID, "their role has ended")
		if m.RecipientID == controller {
			mine = append(mine, m)
		}
	}
	require.Len(t, mine, 1)
	require.Contains(t, mine[0].Body, "Months "+months[0]+". debits and credits differ: "+unbalanced)

	service := closing.NewService(closing.NewRepository(f.pool))
	run, err := service.StartCloseRun(t.Context(), closing.StartCloseRunInput{CompanyID: company, PeriodID: period, ActorID: controller})
	require.NoError(t, err)
	f.exec(`UPDATE period_close_checklist_items SET status='DONE' WHERE period_close_run_id=$1`, run.ID)
	in := closing.TransitionInput{CompanyID: company, RunID: run.ID, ActorID: controller}
	_, err = service.HardClose(t.Context(), in)
	require.ErrorContains(t, err, "without lines: "+empty)
	require.Equal(t, "OPEN", f.text(`SELECT status::text FROM accounting_periods WHERE id=$1`, period))
	c, at := f.signIn("controller"), "/close-runs/"+f.text(`SELECT id::text FROM period_close_runs WHERE period_id=$1`, period)
	_, page := c.tell(at+"/hard-close", nil)
	require.Contains(t, page, "Correct the entries of this month first")
	require.Contains(t, page, "Entries that need attention")

	// They cannot be voided or reversed, so somebody accepts them one by one, and says why. An entry that came
	// after the page was opened, or has changed since, is not among them.
	list := fmt.Sprintf("/accounting/periods/%d/entries", period)
	require.Contains(t, page, `href="`+list+`"`)
	keys := func() (keys []string) {
		_, findings, err := service.Findings(t.Context(), company, period)
		require.NoError(t, err)
		for _, finding := range findings {
			keys = append(keys, finding.Key())
		}
		return keys
	}
	exceptions := func() int64 {
		return f.id(`SELECT COUNT(*) FROM ledger_exceptions x JOIN journal_entries e ON e.id=x.je_id WHERE e.period_id=$1`, ledger)
	}
	seen := keys()
	require.Len(t, seen, 4)
	html := c.do(http.MethodGet, list, nil, nil).Body.String()
	for _, key := range seen {
		require.Contains(t, html, `value="`+key+`"`)
	}
	_, page = c.tell(list, url.Values{"reason": {" "}, "finding": seen})
	require.Contains(t, page, "Alasan wajib diisi")
	_, page = c.tell(list, url.Values{"reason": {"x"}})
	require.Contains(t, page, "Choose the entries")
	stranger := f.signIn("stranger")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, list, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, list, url.Values{"reason": {"x"}, "finding": seen}, nil).Code)
	require.Equal(t, http.StatusForbidden, f.signIn("clerk").do(http.MethodPost, list, url.Values{"reason": {"x"}, "finding": seen}, nil).Code)
	require.Zero(t, exceptions())
	arrived := entry("2093-01-20")
	f.exec(`UPDATE journal_lines SET credit=3 WHERE credit=4 AND je_id=(SELECT id FROM journal_entries WHERE period_id=$1 AND number=$2::bigint)`, ledger, unbalanced)
	_, page = c.tell(list, url.Values{"reason": {"from the old system"}, "finding": seen})
	require.Contains(t, page, "3 accepted as they are")
	require.Len(t, keys(), 2, "the changed one and "+arrived)
	_, page = c.tell(list, url.Values{"reason": {"from the old system"}, "finding": keys()})
	require.Contains(t, page, "2 accepted as they are")
	require.Contains(t, f.text(`SELECT STRING_AGG(meta::text,' ') FROM audit_logs WHERE action='period.accept_entries' AND actor_id=$1`, controller), unbalanced+" UNBALANCED")
	require.Equal(t, "from the old system", f.text(`SELECT DISTINCT x.reason FROM ledger_exceptions x JOIN journal_entries e ON e.id=x.je_id WHERE e.period_id=$1`, ledger))
	_, page = c.tell(at+"/checklist/0", nil)
	require.NotContains(t, page, "Entries that need attention")
	_, err = service.HardClose(t.Context(), in)
	require.NoError(t, err)

	// Something gets in after the close.
	f.exec(`UPDATE accounting_periods SET closed_at='2093-02-03' WHERE id=$1`, period)
	f.exec(`UPDATE journal_entries SET posted_at='2093-02-04' WHERE period_id=$1`, ledger)
	found, err = integrity.Check(t.Context(), f.pool, company, 0)
	require.NoError(t, err)
	require.Len(t, found, 1, "what was accepted stays accepted, what is new does not")
	require.Equal(t, "LATE", found[0].Kind)
	require.EqualValues(t, 6, found[0].Entries)

	// A month without a run, as an earlier release has closed it for others, is dealt with in the same way.
	f.exec(`DELETE FROM period_close_runs WHERE period_id=$1`, period)
	_, page = c.tell(list, url.Values{"reason": {"known"}, "finding": keys()})
	require.Contains(t, page, "6 accepted as they are")
	// What was accepted is found again when it is changed by more.
	f.exec(`UPDATE journal_lines SET credit=1 WHERE credit=3 AND je_id=(SELECT id FROM journal_entries WHERE period_id=$1 AND number=$2::bigint)`, ledger, unbalanced)
	require.Len(t, keys(), 1)
}

// TestEachCompanyAcceptsForItself: an entry between companies is wrong for both.
func TestEachCompanyAcceptsForItself(t *testing.T) {
	f := newHTTPSuite(t)
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	actor := f.user("controller", first)
	_, ledger := f.period(first, 2093, 3)
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, "6"+f.suffix[8:])
	id := f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,posted_by) VALUES($1,'2093-03-10','X',gen_random_uuid(),$2) RETURNING id`, ledger, actor)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit,dim_company_id) VALUES($1,$2,5,0,$3),($1,$2,0,4,$4)`, id, account, first, second)
	check := func(company int64) int {
		found, err := integrity.Findings(t.Context(), f.pool, company, ledger)
		require.NoError(t, err)
		return len(found)
	}
	require.Equal(t, []int{1, 1, 2}, []int{check(first), check(second), check(0)}, "both are told")
	findings, err := integrity.Findings(t.Context(), f.pool, first, ledger)
	require.NoError(t, err)
	accepted, err := integrity.Accept(t.Context(), f.pool, first, ledger, actor, "known", []string{findings[0].Key()})
	require.NoError(t, err)
	require.Len(t, accepted, 1)
	require.Equal(t, []int{0, 1, 1}, []int{check(first), check(second), check(0)})
}
