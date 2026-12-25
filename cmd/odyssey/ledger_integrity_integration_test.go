//go:build integration

package main

import (
	"context"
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
	require.Equal(t, []integrity.Problem{{CompanyID: company, Kind: "UNBALANCED", Entries: 1, Numbers: []string{unbalanced}}, {CompanyID: company, Kind: "EMPTY", Entries: 1, Numbers: []string{empty}},
		{CompanyID: company, Kind: "FOREIGN", Entries: 1, Numbers: []string{foreign}}, {CompanyID: company, Kind: "OUTSIDE", Entries: 1, Numbers: []string{outside}}}, found)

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
	require.Contains(t, mine[0].Body, "debits and credits differ: "+unbalanced)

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

	// They cannot be voided or reversed, so somebody accepts them, and says why.
	_, page = c.tell(at+"/accept-entries", url.Values{"reason": {" "}})
	require.Contains(t, page, "Alasan wajib diisi")
	f.signIn("stranger").do(http.MethodPost, at+"/accept-entries", url.Values{"reason": {"x"}}, nil)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM ledger_exceptions x JOIN journal_entries e ON e.id=x.je_id WHERE e.period_id=$1`, ledger))
	_, page = c.tell(at+"/accept-entries", url.Values{"reason": {"from the old system"}})
	require.NotContains(t, page, "Entries that need attention")
	require.Contains(t, f.text(`SELECT meta::text FROM audit_logs WHERE action='period.accept_entries' AND actor_id=$1`, controller), unbalanced+" UNBALANCED")
	require.Equal(t, "from the old system", f.text(`SELECT DISTINCT x.reason FROM ledger_exceptions x JOIN journal_entries e ON e.id=x.je_id WHERE e.period_id=$1`, ledger))
	_, err = service.HardClose(t.Context(), in)
	require.NoError(t, err)

	// Something gets in after the close.
	f.exec(`UPDATE accounting_periods SET closed_at='2093-02-03' WHERE id=$1`, period)
	f.exec(`UPDATE journal_entries SET posted_at='2093-02-04' WHERE period_id=$1`, ledger)
	found, err = integrity.Check(t.Context(), f.pool, company, 0)
	require.NoError(t, err)
	require.Len(t, found, 1, "what was accepted stays accepted, what is new does not")
	require.Equal(t, "LATE", found[0].Kind)
	require.EqualValues(t, 5, found[0].Entries)
}
