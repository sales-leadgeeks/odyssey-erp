//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closing "github.com/odyssey-erp/odyssey-erp/internal/close"
)

// period creates an accounting period of company covering month of year, which
// no seeded period uses. It returns the close-management and the ledger ids.
func (f *httpSuite) period(company int64, year, month int) (period, ledger int64) {
	first := fmt.Sprintf("%d-%02d-01", year, month)
	ledger = f.id(`INSERT INTO periods(code,start_date,end_date) VALUES($1,$2::date,($2::date+INTERVAL '1 month')::date-1) RETURNING id`, fmt.Sprintf("%d%02d-%s", year, month, f.suffix[10:]), first)
	period = f.id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$2,code,start_date,end_date FROM periods WHERE id=$1 RETURNING id`, ledger, company)
	return period, ledger
}

func (f *httpSuite) text(query string, args ...any) string {
	f.t.Helper()
	var v string
	require.NoError(f.t, f.pool.QueryRow(f.t.Context(), query, args...).Scan(&v), query)
	return v
}

func TestClosePeriodLifecycle(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	controller := f.user("controller", company, "finance.period.close")
	f.user("intruder", other, "finance.period.close")
	c, intruder := f.signIn("controller"), f.signIn("intruder")
	period, ledger := f.period(company, 2091, 1)

	post := func(c *sweepClient, path string, form url.Values) int {
		w := c.do(http.MethodPost, path, form, nil)
		return w.Code
	}
	status := func() string {
		return f.text(`SELECT status||'/'||ledger_period_status(period_id,ARRAY[company_id]) FROM accounting_periods WHERE id=$1`, period)
	}
	start := func(c *sweepClient) { post(c, fmt.Sprintf("/accounting/periods/%d/close-run", period), nil) }
	runs := func() int64 { return f.id(`SELECT COUNT(*) FROM period_close_runs WHERE period_id=$1`, period) }

	start(intruder)
	require.Zero(t, runs(), "another company cannot start a close")
	start(c)
	require.EqualValues(t, 1, runs())
	run := f.id(`SELECT id FROM period_close_runs WHERE period_id=$1`, period)
	page := fmt.Sprintf("/close-runs/%d", run)
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, page, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, intruder.do(http.MethodGet, page, nil, nil).Code)

	// Cancelling needs a reason, belongs to the company, and frees the period.
	require.Equal(t, http.StatusNotFound, post(intruder, page+"/cancel", url.Values{"reason": {"mine now"}}))
	post(c, page+"/cancel", nil)
	require.Equal(t, "IN_PROGRESS", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, run))
	post(c, page+"/cancel", url.Values{"reason": {"wrong month"}})
	require.Equal(t, "CANCELLED", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, run))
	require.Contains(t, f.text(`SELECT notes FROM period_close_runs WHERE id=$1`, run), "wrong month")
	post(c, page+"/soft-close", nil)
	require.Equal(t, "OPEN/OPEN", status(), "a cancelled run closes nothing")
	require.Contains(t, c.do(http.MethodGet, "/accounting/periods?year=2091", nil, nil).Body.String(), fmt.Sprintf("/accounting/periods/%d/close-run", period), "the period offers a new close")

	start(c)
	run = f.id(`SELECT MAX(id) FROM period_close_runs WHERE period_id=$1`, period)
	page = fmt.Sprintf("/close-runs/%d", run)
	require.Equal(t, http.StatusNotFound, post(intruder, page+"/soft-close", nil))
	require.Equal(t, http.StatusNotFound, post(intruder, page+"/hard-close", nil))
	require.Equal(t, "OPEN/OPEN", status())

	post(c, page+"/soft-close", nil)
	require.Equal(t, "SOFT_CLOSED/CLOSED", status())
	post(c, page+"/cancel", url.Values{"reason": {"too late"}})
	require.Equal(t, "IN_PROGRESS", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, run))
	post(c, page+"/reopen", nil)
	require.Equal(t, "SOFT_CLOSED/CLOSED", status(), "reopening needs a reason")
	post(c, page+"/reopen", url.Values{"reason": {"late invoice"}})
	require.Equal(t, "OPEN/OPEN", status())
	start(c)
	require.EqualValues(t, 2, runs(), "the reopened run goes on; there is no second one beside it")
	post(c, page+"/soft-close", nil)

	post(c, page+"/hard-close", nil)
	require.Equal(t, "SOFT_CLOSED/CLOSED", status(), "the checklist is not complete")
	rows, err := f.pool.Query(t.Context(), `SELECT id FROM period_close_checklist_items WHERE period_close_run_id=$1`, run)
	require.NoError(t, err)
	var items []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		items = append(items, id)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, items)
	for _, item := range items {
		path := fmt.Sprintf("%s/checklist/%d", page, item)
		post(intruder, path, url.Values{"status": {"DONE"}})
		require.Equal(t, "PENDING", f.text(`SELECT status FROM period_close_checklist_items WHERE id=$1`, item))
		post(c, path, url.Values{"status": {"DONE"}})
	}
	require.Equal(t, "COMPLETED", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, run))
	post(c, page+"/reopen", url.Values{"reason": {"one more correction"}})
	post(c, page+"/hard-close", nil)
	require.Equal(t, "OPEN/OPEN", status(), "reopening withdraws the sign-off")
	require.EqualValues(t, len(items), f.id(`SELECT COUNT(*) FROM period_close_checklist_items WHERE period_close_run_id=$1 AND status='PENDING'`, run))
	post(c, page+"/soft-close", nil)
	for _, item := range items {
		post(c, fmt.Sprintf("%s/checklist/%d", page, item), url.Values{"status": {"DONE"}})
	}
	post(c, fmt.Sprintf("%s/checklist/%d", page, items[0]), url.Values{"status": {"PENDING"}})
	require.Equal(t, "IN_PROGRESS", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, run), "an item set back makes the run incomplete again")
	post(c, fmt.Sprintf("%s/checklist/%d", page, items[0]), url.Values{"status": {"DONE"}})
	post(c, page+"/hard-close", nil)
	require.Equal(t, "HARD_CLOSED/LOCKED", status())

	for _, action := range []string{"soft-close", "reopen", "cancel"} {
		post(c, page+"/"+action, url.Values{"reason": {"again"}})
		require.Equal(t, "HARD_CLOSED/LOCKED", status(), action+" leaves a hard-closed ledger closed")
	}
	require.Equal(t, "CANCELLED,COMPLETED", f.text(`SELECT string_agg(status::text, ',' ORDER BY id) FROM period_close_runs WHERE period_id=$1`, period))

	require.Equal(t, "period.soft_close,period.reopen,period.soft_close,period.reopen,period.soft_close,period.hard_close",
		f.text(`SELECT string_agg(action, ',' ORDER BY id) FROM audit_logs WHERE actor_id=$1 AND entity='period' AND entity_id=$2`, controller, fmt.Sprint(period)))
	require.Equal(t, "late invoice", f.text(`SELECT meta->>'reason' FROM audit_logs WHERE entity='period' AND entity_id=$1 AND action='period.reopen' ORDER BY id LIMIT 1`, fmt.Sprint(period)))
	_ = ledger
}

// TestEachCompanyClosesItsOwnMonths: the month of the ledger is one for all, its state is not. One company
// could keep a month before, and its close locked the books of everybody.
func TestEachCompanyClosesItsOwnMonths(t *testing.T) {
	f := newHTTPSuite(t)
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	controller := f.user("controller", first, "finance.period.close", "finance.gl.edit")
	f.user("other", second, "finance.period.close", "finance.gl.edit")
	a, b := f.signIn("controller"), f.signIn("other")
	month := func(name, from, to string) url.Values {
		return url.Values{"name": {name}, "start_date": {from}, "end_date": {to}}
	}
	a.tell("/accounting/periods", month("Jul A"+f.suffix[12:], "2091-07-01", "2091-07-31"))
	_, page := b.tell("/accounting/periods", month("Jul B"+f.suffix[12:], "2091-07-01", "2091-07-31"))
	require.Contains(t, page, "Jul B")
	require.NotContains(t, page, "Jul A")
	ledger := f.id(`SELECT id FROM periods WHERE start_date='2091-07-01'`)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM accounting_periods WHERE period_id=$1`, ledger))
	_, page = b.tell("/accounting/periods", month("Odd"+f.suffix[12:], "2091-08-15", "2091-09-14"))
	require.Contains(t, page, "Odd", "dates that nobody uses yet")
	_, page = a.tell("/accounting/periods", month("Aug"+f.suffix[12:], "2091-08-01", "2091-08-31"))
	require.Contains(t, page, "Another company uses other period dates for these days")

	period := f.id(`SELECT id FROM accounting_periods WHERE period_id=$1 AND company_id=$2`, ledger, first)
	b.tell(fmt.Sprintf("/accounting/periods/%d/close-run", period), nil)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM period_close_runs WHERE period_id=$1`, period), "the row of another company")
	service := closing.NewService(closing.NewRepository(f.pool))
	run, err := service.StartCloseRun(t.Context(), closing.StartCloseRunInput{CompanyID: first, PeriodID: period, ActorID: controller})
	require.NoError(t, err)

	debit := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, "9"+f.suffix[8:])
	credit := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','REVENUE') RETURNING id`, "8"+f.suffix[8:])
	books := journals.NewService(journals.NewRepository(f.pool), nil, service)
	entry := func(companies ...int64) journals.PostingInput {
		in := journals.PostingInput{PeriodID: ledger, Date: time.Date(2091, 7, 10, 0, 0, 0, 0, time.UTC), SourceModule: "TEST", SourceID: uuid.New(), PostedBy: controller,
			Lines: []journals.PostingLineInput{{AccountID: debit, Debit: 5}, {AccountID: credit, Credit: 5}}}
		if in.CompanyID = companies[0]; len(companies) > 1 {
			in.CompanyID, in.Group, in.Lines[0].CompanyID, in.Lines[1].CompanyID = 0, true, &companies[0], &companies[1]
		}
		return in
	}
	post := func(in journals.PostingInput) error { _, err := books.PostJournal(t.Context(), in); return err }
	inTx := func(in journals.PostingInput) error {
		return pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			_, err := books.PostJournalInTx(t.Context(), tx, in)
			return err
		})
	}
	find := func(company int64) error {
		_, err := periods.NewRepository(f.pool).FindOpenPeriodByDate(t.Context(), company, time.Date(2091, 7, 31, 0, 0, 0, 0, time.UTC))
		return err
	}
	in := closing.TransitionInput{CompanyID: first, RunID: run.ID, ActorID: controller, Reason: "x"}

	// A posting that is under way ends before the close, and one that begins during it sees the close.
	held, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = books.PostJournalInTx(t.Context(), held, entry(first))
	require.NoError(t, err)
	f.exec(`UPDATE period_close_checklist_items SET status='DONE' WHERE period_close_run_id=$1`, run.ID)
	closed := make(chan error, 1)
	go func() { _, err := service.HardClose(t.Context(), in); closed <- err }()
	f.waitForLock()
	late := make(chan error, 2)
	go func() { late <- inTx(entry(first)) }()
	go func() { late <- post(entry(first)) }()
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, held.Commit(t.Context()))
	require.NoError(t, <-closed)
	posted := 0
	for range 2 {
		if err := <-late; err == nil {
			posted++ // it got the lock before the close did
		} else {
			require.ErrorIs(t, err, accountingshared.ErrPeriodLocked)
		}
	}
	require.EqualValues(t, 1+posted, f.id(`SELECT COUNT(*) FROM journal_entries WHERE period_id=$1`, ledger))

	for name, attempt := range map[string]func() error{"alone": func() error { return post(entry(first)) }, "in a transaction": func() error { return inTx(entry(first)) }, "between both": func() error { return inTx(entry(first, second)) }} {
		require.ErrorIs(t, attempt(), accountingshared.ErrPeriodLocked, name)
	}
	require.ErrorIs(t, find(first), accountingshared.ErrInvalidPeriod)
	require.NoError(t, post(entry(second)))
	require.NoError(t, inTx(entry(second)))
	require.NoError(t, find(second))
	one, two := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "HO"+f.suffix[8:]), f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "HT"+f.suffix[8:])
	form := url.Values{"date": {"2091-07-31"}, "memo": {"x"}, "account_id": {fmt.Sprint(one), fmt.Sprint(two)}, "debit": {"1", ""}, "credit": {"", "1"}}
	require.Contains(t, a.do(http.MethodPost, "/accounting/journals", form, nil).Body.String(), "is closed")
	require.Equal(t, http.StatusSeeOther, b.do(http.MethodPost, "/accounting/journals", form, nil).Code)
}

// TestAHardCloseHoldsWhateverTheLedgerSays: the month of the ledger may have a state of its own, from the time
// before each company had one or set by hand for a consolidation.
func TestAHardCloseHoldsWhateverTheLedgerSays(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	service := closing.NewService(closing.NewRepository(f.pool))
	for month, state := range []string{"OPEN", "CLOSED", "OPEN_CONSOL"} {
		_, ledger := f.period(company, 2079, month+1)
		f.exec(`UPDATE periods SET status=$2::period_status WHERE id=$1`, ledger, state)
		f.exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE period_id=$1`, ledger)
		require.Equal(t, "LOCKED", f.text(`SELECT ledger_period_status($1,ARRAY[$2::bigint])`, ledger, company), state)
		require.ErrorIs(t, service.EnsurePeriodOpenForPosting(t.Context(), ledger, []int64{company}), closing.ErrPeriodHardClosed, state)
	}
}

// TestCompaniesWithDifferentMonths: two companies whose months had different dates before go on like that. Each
// posts into its own, and a month that it has closed is not open again under the dates of the other. A
// month that was mistyped can be taken back.
func TestCompaniesWithDifferentMonths(t *testing.T) {
	f := newHTTPSuite(t)
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	third, _, _ := f.company("C")
	controller := f.user("controller", first, "finance.period.close")
	f.user("other", second, "finance.period.close")
	service := closing.NewService(closing.NewRepository(f.pool))
	date := func(day string) time.Time { d, err := time.Parse("2006-01-02", day); require.NoError(t, err); return d }
	create := func(company int64, from, to string) error {
		_, err := service.CreatePeriod(t.Context(), closing.CreatePeriodInput{CompanyID: company, ActorID: controller, Name: from + f.suffix[14:], StartDate: date(from), EndDate: date(to)})
		return err
	}
	legacy := func(company int64, from, to string) int64 {
		ledger := f.id(`INSERT INTO periods(code,start_date,end_date) VALUES($1||RIGHT($2,6),$1::date,$3::date) RETURNING id`, from, f.suffix, to)
		f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$2,code,start_date,end_date FROM periods WHERE id=$1`, ledger, company)
		return ledger
	}
	july, fiscal := legacy(first, "2095-07-01", "2095-07-31"), legacy(second, "2095-06-26", "2095-07-25")
	require.NoError(t, create(second, "2095-07-26", "2095-08-25"))
	require.NoError(t, create(first, "2095-08-01", "2095-08-31"), "its own calendar goes on")
	require.NoError(t, create(third, "2095-08-01", "2095-08-31"), "the same dates as somebody")
	require.ErrorIs(t, create(third, "2095-09-10", "2095-10-09"), nil)
	require.ErrorIs(t, create(first, "2095-07-01", "2096-08-01"), closing.ErrPeriodTooLong)

	of := func(company int64, day string) int64 {
		return f.id(`SELECT ledger_period_of($1,$2::date)`, company, day)
	}
	require.Equal(t, july, of(first, "2095-07-10"))
	require.Equal(t, fiscal, of(second, "2095-07-10"))
	f.exec(`UPDATE accounting_periods SET status='HARD_CLOSED' WHERE period_id=$1`, july)
	open := periods.NewRepository(f.pool)
	_, err := open.FindOpenPeriodByDate(t.Context(), first, date("2095-07-10"))
	require.ErrorIs(t, err, accountingshared.ErrInvalidPeriod)
	_, err = open.FindOpenPeriodByDate(t.Context(), second, date("2095-07-10"))
	require.NoError(t, err)
	require.ErrorIs(t, service.EnsurePeriodOpenForPosting(t.Context(), fiscal, []int64{first}), closing.ErrPeriodHardClosed, "the dates of the other are no way around it")
	require.NoError(t, service.EnsurePeriodOpenForPosting(t.Context(), fiscal, []int64{second}))

	// Taking a month back.
	row := func(company int64, from string) int64 {
		return f.id(`SELECT id FROM accounting_periods WHERE company_id=$1 AND start_date=$2::date`, company, from)
	}
	typo := row(second, "2095-07-26")
	a, b := f.signIn("controller"), f.signIn("other")
	require.Equal(t, http.StatusNotFound, a.do(http.MethodPost, fmt.Sprintf("/accounting/periods/%d/delete", typo), nil, nil).Code)
	_, page := b.tell(fmt.Sprintf("/accounting/periods/%d/delete", typo), nil)
	require.Contains(t, page, "The period was deleted")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM periods WHERE start_date='2095-07-26'`))
	august := f.id(`SELECT id FROM periods WHERE start_date='2095-08-01'`)
	f.exec(`INSERT INTO journal_entries(period_id,date,source_module,source_id,company_id) VALUES($1,'2095-08-02','X',gen_random_uuid(),$2)`, august, first)
	require.ErrorIs(t, service.DeletePeriod(t.Context(), first, row(first, "2095-08-01"), controller), closing.ErrPeriodInUse)
	require.NoError(t, service.DeletePeriod(t.Context(), third, row(third, "2095-08-01"), controller))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM periods WHERE id=$1`, august), "another company keeps it")
	// One that keeps no month of its own has booked in the only one there is.
	september := row(third, "2095-09-10")
	f.exec(`INSERT INTO journal_entries(period_id,date,source_module,source_id,company_id) SELECT period_id,'2095-09-12','X',gen_random_uuid(),$2 FROM accounting_periods WHERE id=$1`, september, first)
	require.ErrorIs(t, service.DeletePeriod(t.Context(), third, september, controller), closing.ErrPeriodInUse)
	// A month that is only there because somebody else closed it does not stand in the way of the next one.
	october := legacy(first, "2095-10-01", "2095-10-31")
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status,metadata) SELECT id,$2,'copy',start_date,end_date,'HARD_CLOSED','{"copied_from":1}' FROM periods WHERE id=$1`, october, second)
	require.NoError(t, create(second, "2095-09-26", "2095-10-25"))
	require.ErrorIs(t, create(second, "2095-10-01", "2095-10-31"), closing.ErrPeriodOverlap)
	require.ErrorIs(t, service.DeletePeriod(t.Context(), first, row(first, "2095-07-01"), controller), closing.ErrPeriodInUse, "a closed one")
}

// TestDeletingAMonthWaitsForPostings: an entry that is under way when somebody takes back the month keeps it.
func TestDeletingAMonthWaitsForPostings(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	controller := f.user("controller", company, "finance.period.close")
	period, ledger := f.period(company, 2097, 1)
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT id,$2,code,start_date,end_date FROM periods WHERE id=$1`, ledger, other)
	service := closing.NewService(closing.NewRepository(f.pool))
	books := journals.NewService(journals.NewRepository(f.pool), nil, service)
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, "8"+f.suffix[8:])
	held, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = books.PostJournalInTx(t.Context(), held, journals.PostingInput{CompanyID: company, PeriodID: ledger, Date: time.Date(2097, 1, 5, 0, 0, 0, 0, time.UTC), SourceModule: "SUITE", SourceID: uuid.New(), Memo: "x", PostedBy: controller,
		Lines: []journals.PostingLineInput{{AccountID: account, Debit: 5}, {AccountID: account, Credit: 5}}})
	require.NoError(t, err)
	deleted := make(chan error, 1)
	go func() { deleted <- service.DeletePeriod(t.Context(), company, period, controller) }()
	f.waitForLock()
	require.NoError(t, held.Commit(t.Context()))
	require.ErrorIs(t, <-deleted, closing.ErrPeriodInUse)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM accounting_periods WHERE id=$1`, period))
}

// TestCompaniesKeepTheSameMonthsAtOnce: requests for the same months of the ledger take turns.
func TestCompaniesKeepTheSameMonthsAtOnce(t *testing.T) {
	f := newHTTPSuite(t)
	service := closing.NewService(closing.NewRepository(f.pool))
	actor := int64(0)
	companies := make([]int64, 8)
	for i := range companies {
		companies[i], _, _ = f.company(fmt.Sprint("N", i))
		actor = f.user(fmt.Sprint("closer", i), companies[i])
	}
	var wg sync.WaitGroup
	errs := make([]error, 8*6)
	for i, company := range companies {
		for month := range 6 {
			wg.Go(func() {
				start := time.Date(2096, time.Month(month+1), 1, 0, 0, 0, 0, time.UTC)
				_, errs[i*6+month] = service.CreatePeriod(t.Context(), closing.CreatePeriodInput{CompanyID: company, ActorID: actor, Name: start.Format("2006-01"), StartDate: start, EndDate: start.AddDate(0, 1, -1)})
			})
		}
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 6, f.id(`SELECT COUNT(*) FROM periods WHERE start_date BETWEEN '2096-01-01' AND '2096-06-30'`))
}

// TestReopeningWithdrawsEverySignOff starts from what two simultaneous starts
// used to leave behind: a finished run beside an open one.
func TestReopeningWithdrawsEverySignOff(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	controller := f.user("controller", company, "finance.period.close")
	service := closing.NewService(closing.NewRepository(f.pool))
	period, _ := f.period(company, 2086, 1)
	run, err := service.StartCloseRun(t.Context(), closing.StartCloseRunInput{CompanyID: company, PeriodID: period, ActorID: controller})
	require.NoError(t, err)
	f.exec(`UPDATE period_close_checklist_items SET status='DONE' WHERE period_close_run_id=$1`, run.ID)
	f.exec(`UPDATE period_close_runs SET status='COMPLETED' WHERE id=$1`, run.ID)
	leftover := f.id(`INSERT INTO period_close_runs(company_id,period_id,status,created_by) VALUES($1,$2,'IN_PROGRESS',$3) RETURNING id`, company, period, controller)
	in := closing.TransitionInput{CompanyID: company, RunID: run.ID, ActorID: controller, Reason: "late invoice"}
	_, err = service.SoftClose(t.Context(), in)
	require.NoError(t, err)
	_, err = service.Reopen(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, "CANCELLED", f.text(`SELECT status FROM period_close_runs WHERE id=$1`, leftover))
	_, err = service.HardClose(t.Context(), in)
	require.ErrorIs(t, err, closing.ErrChecklistIncomplete)

	// Once the period belongs to another company, this run decides nothing.
	f.exec(`UPDATE accounting_periods SET company_id=$1 WHERE id=$2`, other, period)
	_, err = service.SoftClose(t.Context(), in)
	require.ErrorIs(t, err, closing.ErrRunNotFound)
}

func TestSimultaneousStartsMakeOneCloseRun(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	controller := f.user("controller", company, "finance.period.close")
	service := closing.NewService(closing.NewRepository(f.pool))
	for month := 1; month <= 6; month++ {
		period, _ := f.period(company, 2088, month)
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = service.StartCloseRun(t.Context(), closing.StartCloseRunInput{CompanyID: company, PeriodID: period, ActorID: controller})
			})
		}
		wg.Wait()
		started := 0
		for _, err := range errs {
			if err == nil {
				started++
				continue
			}
			require.ErrorIs(t, err, closing.ErrActiveRunExists)
		}
		require.Equal(t, 1, started)
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM period_close_runs WHERE period_id=$1`, period))
	}
}

func TestManualJournalStaysInsideTheCompany(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("clerk", company, "finance.gl.edit")
	_, ledger := f.period(company, 2092, 1)
	f.period(other, 2092, 2)
	account := func(company int64, code string) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,'ASSET',$2) RETURNING id`, code+f.suffix, company)
	}
	debit, credit, foreign := account(company, "D"), account(company, "C"), account(other, "F")
	department := f.id(`INSERT INTO departments(company_id,code,name) VALUES($1,'D1','Foreign department') RETURNING id`, other)
	c := f.signIn("clerk")
	form := func(change func(url.Values)) url.Values {
		v := url.Values{"period_id": {fmt.Sprint(ledger)}, "date": {"2092-01-31"}, "memo": {"suite " + f.suffix},
			"account_id": {fmt.Sprint(debit), fmt.Sprint(credit)}, "debit": {"100.25", ""}, "credit": {"", "100.25"}}
		if change != nil {
			change(v)
		}
		return v
	}
	entries := func() int64 { return f.id(`SELECT COUNT(*) FROM journal_entries WHERE memo=$1`, "suite "+f.suffix) }
	for name, change := range map[string]func(url.Values){
		"foreign account":    func(v url.Values) { v["account_id"][1] = fmt.Sprint(foreign) },
		"foreign department": func(v url.Values) { v["department_id"] = []string{fmt.Sprint(department)} },
		"not a number":       func(v url.Values) { v["debit"][0], v["credit"][1] = "NaN", "NaN" },
		"infinite":           func(v url.Values) { v["debit"][0], v["credit"][1] = "Inf", "Inf" },
		"fraction of a cent": func(v url.Values) { v["debit"][0], v["credit"][1] = "1.005", "1.005" },
		"unbalanced":         func(v url.Values) { v["credit"][1] = "100.24" },
	} {
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/accounting/journals", form(change), nil).Code, name)
	}
	require.Zero(t, entries())
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/accounting/journals", form(nil), nil).Code)
	require.EqualValues(t, 1, entries())
	entry := f.id(`SELECT id FROM journal_entries WHERE memo=$1`, "suite "+f.suffix)
	require.Equal(t, "100.25/100.25", f.text(`SELECT SUM(debit)||'/'||SUM(credit) FROM journal_lines WHERE je_id=$1 AND dim_company_id=$2`, entry, company))

	newForm := c.do(http.MethodGet, "/accounting/journals/new", nil, nil).Body.String()
	require.Contains(t, newForm, "D"+f.suffix)
	require.NotContains(t, newForm, "F"+f.suffix)
	require.NotContains(t, newForm, "Foreign department")
	// Without a month from the caller it is that of the day. The calendar is shared, whoever created the month.
	next := form(func(v url.Values) { v.Del("period_id"); v.Set("date", "2092-02-01") })
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/accounting/journals", next, nil).Code)
	require.Equal(t, "2092-02-01", f.text(`SELECT p.start_date::text FROM journal_entries e JOIN periods p ON p.id=e.period_id WHERE e.memo=$1 ORDER BY e.id DESC LIMIT 1`, "suite "+f.suffix))

	page := fmt.Sprintf("/accounting/journals/%d", entry)
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), page+"/void")
	c.do(http.MethodPost, page+"/reverse", nil, nil)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM journal_entries WHERE source_module='MANUAL:REVERSAL' AND period_id=$1`, ledger))
	body := c.do(http.MethodGet, page, nil, nil).Body.String()
	require.NotContains(t, body, page+"/void")
	require.NotContains(t, body, page+"/reverse")
	require.Contains(t, body, "has been reversed")
}

// TestCloseRunsAreOfferedWhereTheyAreServed: the period list links only to
// pages the release profile has.
func TestCloseRunsAreOfferedWhereTheyAreServed(t *testing.T) {
	for month, tc := range []struct {
		profile string
		served  bool
	}{{"v0.10-core", false}, {"v0.11-finance", true}, {"full", true}} {
		t.Run(tc.profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, tc.profile)
			company, _, _ := f.company("A")
			f.user("controller", company, "finance.period.close")
			period, _ := f.period(company, 2084, month+1)
			c := f.signIn("controller")
			start := fmt.Sprintf("/accounting/periods/%d/close-run", period)
			page := c.do(http.MethodGet, "/accounting/periods?year=2084", nil, nil)
			require.Equal(t, http.StatusOK, page.Code)
			require.Equal(t, tc.served, strings.Contains(page.Body.String(), start))
			w := c.do(http.MethodPost, start, nil, nil)
			if !tc.served {
				require.Equal(t, http.StatusNotFound, w.Code)
				require.Zero(t, f.id(`SELECT COUNT(*) FROM period_close_runs WHERE period_id=$1`, period))
				return
			}
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.Equal(t, http.StatusOK, c.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Code)
		})
	}
}
