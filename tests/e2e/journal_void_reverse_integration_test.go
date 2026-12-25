//go:build integration

package e2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Manual journal void and reversal against a real PostgreSQL.
//
// Every case runs in its own scratch database created on the PG_DSN server by
// newRC11ScratchDB (dropped when the case ends; skipped without PG_DSN). That
// matters because the reversal target is "the next OPEN ledger period after
// the original", looked up across the whole ledger: a case must not see the
// periods of another. Like the other RC11 suites it must not call t.Parallel()
// and CI runs the package with -p 1.
//
// The journal service is built the way cmd/odyssey/main.go builds it: the real
// close service is the posting guard and the audit logger is the audit port.
// The guard needs an accounting_periods row for every ledger period a journal
// is posted into, so this suite inserts one for each period it uses, except in
// the case that proves a missing row fails closed.
//
// audit_logs.actor_id is a NOT NULL foreign key to users, so the actor is a
// real user row.

type jvSuite struct {
	t          *testing.T
	pool       *pgxpool.Pool
	svc        *journals.Service
	companyID  int64
	actorID    int64
	debitAcct  int64
	creditAcct int64
}

func newJVSuite(t *testing.T) *jvSuite {
	t.Helper()
	dsn, _, _ := newRC11ScratchDB(t) // skips when PG_DSN is unset
	p, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(p.Close)

	closeSvc := closepkg.NewService(closepkg.NewRepository(p))
	s := &jvSuite{
		t:    t,
		pool: p,
		svc:  journals.NewService(journals.NewRepository(p), appshared.NewAuditLogger(p), closeSvc),
	}
	s.scan(&s.companyID, `INSERT INTO companies(code,name,base_currency) VALUES('JVR','Journal void/reverse integration','IDR') RETURNING id`)
	s.scan(&s.actorID, `INSERT INTO users(email,password_hash) VALUES('jvr@example.test','integration') RETURNING id`)
	s.scan(&s.debitAcct, `INSERT INTO accounts(code,name,type,company_id) VALUES('JVR-DR','JVR debit','ASSET'::account_type,$1) RETURNING id`, s.companyID)
	s.scan(&s.creditAcct, `INSERT INTO accounts(code,name,type,company_id) VALUES('JVR-CR','JVR credit','REVENUE'::account_type,$1) RETURNING id`, s.companyID)
	return s
}

func (s *jvSuite) scan(dst any, sql string, args ...any) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(), sql, args...).Scan(dst), sql)
}

func (s *jvSuite) exec(sql string, args ...any) {
	s.t.Helper()
	_, err := s.pool.Exec(context.Background(), sql, args...)
	require.NoError(s.t, err, sql)
}

func (s *jvSuite) count(sql string, args ...any) int {
	s.t.Helper()
	var n int
	s.scan(&n, sql, args...)
	return n
}

func jvMonth(i int) time.Time { return time.Date(2031, time.Month(1+i), 1, 0, 0, 0, 0, time.UTC) }

// period inserts the ledger period of the given month (ledger status:
// OPEN/CLOSED/LOCKED) and, unless accountingStatus is empty, its close-management
// accounting_periods row (OPEN/SOFT_CLOSED/HARD_CLOSED).
func (s *jvSuite) period(month time.Time, ledgerStatus, accountingStatus string) int64 {
	s.t.Helper()
	var id int64
	s.scan(&id, `INSERT INTO periods(code,start_date,end_date,status)
 VALUES('JV'||to_char($1::date,'YYYYMM'), $1::date, ($1::date + interval '1 month - 1 day')::date, $2::period_status) RETURNING id`, month, ledgerStatus)
	if accountingStatus != "" {
		s.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status)
 SELECT id,$2,code,start_date,end_date,$3::accounting_period_status FROM periods WHERE id=$1`, id, s.companyID, accountingStatus)
	}
	return id
}

// post posts a 100.00 journal (debit debitAcct, credit creditAcct) of the
// given source module on the fifth day of the period's month.
func (s *jvSuite) post(periodID int64, month time.Time, module string) journals.JournalEntry {
	s.t.Helper()
	cid := s.companyID
	entry, err := s.svc.PostJournal(context.Background(), journals.PostingInput{
		CompanyID:    cid,
		PeriodID:     periodID,
		Date:         month.AddDate(0, 0, 4),
		SourceModule: module,
		SourceID:     uuid.New(),
		Memo:         "jvr " + module,
		PostedBy:     s.actorID,
		Lines: []journals.PostingLineInput{
			{AccountID: s.debitAcct, Debit: 100, CompanyID: &cid},
			{AccountID: s.creditAcct, Credit: 100, CompanyID: &cid},
		},
	})
	require.NoError(s.t, err)
	return entry
}

func (s *jvSuite) void(id int64, reason string) error {
	_, err := s.svc.VoidJournal(context.Background(), journals.VoidInput{EntryID: id, CompanyID: s.companyID, ActorID: s.actorID, Reason: reason})
	return err
}

func (s *jvSuite) reverse(id int64) (journals.JournalEntry, error) {
	return s.svc.ReverseJournal(context.Background(), journals.ReverseInput{EntryID: id, CompanyID: s.companyID, ActorID: s.actorID})
}

func (s *jvSuite) status(id int64) string {
	s.t.Helper()
	var st string
	s.scan(&st, `SELECT status::text FROM journal_entries WHERE id=$1`, id)
	return st
}

// reversals counts the MANUAL:REVERSAL entries in the ledger.
func (s *jvSuite) reversals() int {
	return s.count(`SELECT COUNT(*) FROM journal_entries WHERE source_module='MANUAL:REVERSAL'`)
}

func (s *jvSuite) audits(action string, entityID int64) int {
	return s.count(`SELECT COUNT(*) FROM audit_logs WHERE action=$1 AND entity='journal_entry' AND entity_id=$2`, action, fmt.Sprint(entityID))
}

type jvCounts struct{ Journals, Lines, Links, Audits int }

func (s *jvSuite) counts() jvCounts {
	return jvCounts{
		Journals: s.count(`SELECT COUNT(*) FROM journal_entries`),
		Lines:    s.count(`SELECT COUNT(*) FROM journal_lines`),
		Links:    s.count(`SELECT COUNT(*) FROM source_links`),
		Audits:   s.count(`SELECT COUNT(*) FROM audit_logs`),
	}
}

type jvLine struct{ debit, credit int64 } // cents

func (s *jvSuite) lines(entryID int64) map[int64]jvLine {
	s.t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT account_id, ROUND(debit*100)::bigint, ROUND(credit*100)::bigint FROM journal_lines WHERE je_id=$1`, entryID)
	require.NoError(s.t, err)
	defer rows.Close()
	out := map[int64]jvLine{}
	for rows.Next() {
		var acct, d, c int64
		require.NoError(s.t, rows.Scan(&acct, &d, &c))
		l := out[acct]
		l.debit += d
		l.credit += c
		out[acct] = l
	}
	require.NoError(s.t, rows.Err())
	return out
}

// TestJournalVoidReverseReverse: reversing a POSTED manual journal posts a
// second POSTED entry with the debit/credit swapped and a source_links row, in
// the original's open period, leaves the original POSTED and writes the audit
// row; reversing it again is a conflict and creates no third entry.
func TestJournalVoidReverseReverse(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")
	orig := s.post(pid, m, "MANUAL")

	rev, err := s.reverse(orig.ID)
	require.NoError(t, err)
	require.NotEqual(t, orig.ID, rev.ID)
	require.Equal(t, "MANUAL:REVERSAL", rev.SourceModule)

	require.Equal(t, "POSTED", s.status(orig.ID), "the original stays POSTED")
	require.Equal(t, "POSTED", s.status(rev.ID))
	require.Equal(t, 2, s.count(`SELECT COUNT(*) FROM journal_entries`))

	var revPeriod int64
	var revDate, origDate time.Time
	s.scan(&revPeriod, `SELECT period_id FROM journal_entries WHERE id=$1`, rev.ID)
	s.scan(&revDate, `SELECT date FROM journal_entries WHERE id=$1`, rev.ID)
	s.scan(&origDate, `SELECT date FROM journal_entries WHERE id=$1`, orig.ID)
	require.Equal(t, pid, revPeriod)
	require.True(t, origDate.Equal(revDate), "open period: reversal keeps the original date (%v vs %v)", origDate, revDate)

	require.Equal(t, map[int64]jvLine{s.debitAcct: {debit: 10000}, s.creditAcct: {credit: 10000}}, s.lines(orig.ID))
	require.Equal(t, map[int64]jvLine{s.debitAcct: {credit: 10000}, s.creditAcct: {debit: 10000}}, s.lines(rev.ID), "lines are swapped")

	var module string
	require.Equal(t, 1, s.count(`SELECT COUNT(*) FROM source_links WHERE je_id=$1`, rev.ID))
	s.scan(&module, `SELECT module FROM source_links WHERE je_id=$1`, rev.ID)
	require.Equal(t, "MANUAL:REVERSAL", module)

	require.Equal(t, 1, s.audits("journal.reverse", orig.ID))
	var actor int64
	var meta string
	s.scan(&actor, `SELECT actor_id FROM audit_logs WHERE action='journal.reverse' AND entity_id=$1`, fmt.Sprint(orig.ID))
	s.scan(&meta, `SELECT meta::text FROM audit_logs WHERE action='journal.reverse' AND entity_id=$1`, fmt.Sprint(orig.ID))
	require.Equal(t, s.actorID, actor)
	require.Contains(t, meta, fmt.Sprintf(`"reversal_id": %d`, rev.ID))

	// Second reversal: conflict, nothing written.
	before := s.counts()
	_, err = s.reverse(orig.ID)
	require.ErrorIs(t, err, shared.ErrAlreadyReversed)
	require.Equal(t, before, s.counts(), "a rejected reversal writes nothing")
	require.Equal(t, 2, s.count(`SELECT COUNT(*) FROM journal_entries`), "no third entry")
}

// TestJournalVoidReverseVoid: voiding a fresh manual journal marks it VOID and
// writes the audit row; a reversed journal can no longer be voided, and a
// voided one can no longer be reversed or voided again.
func TestJournalVoidReverseVoid(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")

	fresh := s.post(pid, m, "MANUAL")
	require.NoError(t, s.void(fresh.ID, "typo in amount"))
	require.Equal(t, "VOID", s.status(fresh.ID))
	require.Equal(t, 1, s.audits("journal.void", fresh.ID))
	var actor int64
	var meta string
	s.scan(&actor, `SELECT actor_id FROM audit_logs WHERE action='journal.void' AND entity_id=$1`, fmt.Sprint(fresh.ID))
	s.scan(&meta, `SELECT meta::text FROM audit_logs WHERE action='journal.void' AND entity_id=$1`, fmt.Sprint(fresh.ID))
	require.Equal(t, s.actorID, actor)
	require.Contains(t, meta, "typo in amount")

	before := s.counts()
	_, err := s.reverse(fresh.ID)
	require.ErrorIs(t, err, shared.ErrInvalidStatus, "a VOID entry cannot be reversed")
	require.ErrorIs(t, s.void(fresh.ID, "again"), shared.ErrInvalidStatus, "a VOID entry cannot be voided twice")
	require.Equal(t, before, s.counts())

	reversed := s.post(pid, m, "MANUAL")
	_, err = s.reverse(reversed.ID)
	require.NoError(t, err)
	before = s.counts()
	require.ErrorIs(t, s.void(reversed.ID, "after reversal"), shared.ErrAlreadyReversed)
	require.Equal(t, "POSTED", s.status(reversed.ID))
	require.Equal(t, before, s.counts(), "a rejected void writes nothing")
}

// TestJournalVoidReverseReversalEntry: a MANUAL:REVERSAL entry can never be
// voided or reversed (ErrInvalidSource), so a mistaken reversal is corrected
// with a new manual journal.
func TestJournalVoidReverseReversalEntry(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")
	orig := s.post(pid, m, "MANUAL")
	rev, err := s.reverse(orig.ID)
	require.NoError(t, err)

	before := s.counts()
	require.ErrorIs(t, s.void(rev.ID, "undo the reversal"), shared.ErrInvalidSource)
	_, err = s.reverse(rev.ID)
	require.ErrorIs(t, err, shared.ErrInvalidSource)
	require.Equal(t, "POSTED", s.status(rev.ID))
	require.Equal(t, before, s.counts())
}

// TestJournalVoidReverseNonManualAndForeign: only MANUAL entries are
// voidable/reversible, and an entry whose lines belong to another company is
// not found.
func TestJournalVoidReverseNonManualAndForeign(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")

	ar := s.post(pid, m, "AR")
	before := s.counts()
	require.ErrorIs(t, s.void(ar.ID, "x"), shared.ErrInvalidSource)
	_, err := s.reverse(ar.ID)
	require.ErrorIs(t, err, shared.ErrInvalidSource)
	require.Equal(t, "POSTED", s.status(ar.ID))
	require.Equal(t, before, s.counts())

	manual := s.post(pid, m, "MANUAL")
	var other int64
	s.scan(&other, `INSERT INTO companies(code,name,base_currency) VALUES('JVR2','Other company','IDR') RETURNING id`)
	_, err = s.svc.VoidJournal(context.Background(), journals.VoidInput{EntryID: manual.ID, CompanyID: other, ActorID: s.actorID})
	require.ErrorIs(t, err, shared.ErrJournalNotFound)
	_, err = s.svc.ReverseJournal(context.Background(), journals.ReverseInput{EntryID: manual.ID, CompanyID: other, ActorID: s.actorID})
	require.ErrorIs(t, err, shared.ErrJournalNotFound)
	require.Equal(t, "POSTED", s.status(manual.ID))
}

// TestJournalVoidReverseAuditSameCommit: the audit row is written in the
// transaction of the void/reversal. A failing audit insert (actor that is not
// a users row) rolls the whole operation back, which can only happen if the
// audit write shares the commit.
func TestJournalVoidReverseAuditSameCommit(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")
	ghost := s.actorID + 1_000_000 // no such user: audit_logs.actor_id FK fails

	voidMe := s.post(pid, m, "MANUAL")
	before := s.counts()
	_, err := s.svc.VoidJournal(context.Background(), journals.VoidInput{EntryID: voidMe.ID, CompanyID: s.companyID, ActorID: ghost, Reason: "x"})
	require.Error(t, err)
	require.Equal(t, "POSTED", s.status(voidMe.ID), "void rolled back with its audit row")
	require.Equal(t, before, s.counts())

	reverseMe := s.post(pid, m, "MANUAL")
	before = s.counts()
	_, err = s.svc.ReverseJournal(context.Background(), journals.ReverseInput{EntryID: reverseMe.ID, CompanyID: s.companyID, ActorID: ghost})
	require.Error(t, err)
	require.Zero(t, s.reversals(), "reversal rolled back with its audit row")
	require.Equal(t, before, s.counts())

	// With a real actor both succeed and each leaves exactly one audit row.
	require.NoError(t, s.void(voidMe.ID, "ok"))
	rev, err := s.reverse(reverseMe.ID)
	require.NoError(t, err)
	require.Equal(t, 1, s.audits("journal.void", voidMe.ID))
	require.Equal(t, 1, s.audits("journal.reverse", reverseMe.ID))
	require.Equal(t, "POSTED", s.status(rev.ID))
}

// jvRaceBlocker holds the original period's row lock (FOR UPDATE, the first
// lock void and reverse both take) in its own transaction so that the writers
// started meanwhile queue on it in a known order. Both writers have by then
// already read the entry, so they overlap for sure.
type jvRaceBlocker struct {
	t  *testing.T
	p  *pgxpool.Pool
	tx pgx.Tx
}

func jvBlockPeriod(t *testing.T, p *pgxpool.Pool, periodID int64) *jvRaceBlocker {
	t.Helper()
	ctx := context.Background()
	tx, err := p.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SELECT id FROM periods WHERE id=$1 FOR UPDATE`, periodID)
	require.NoError(t, err)
	return &jvRaceBlocker{t: t, p: p, tx: tx}
}

// waitForWaiters blocks until n backends other than the blocker wait on the
// period row lock.
func (b *jvRaceBlocker) waitForWaiters(n int) {
	b.t.Helper()
	pid := int64(b.tx.Conn().PgConn().PID())
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		require.NoError(b.t, b.p.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> $1 AND wait_event_type = 'Lock' AND query LIKE '%FROM periods WHERE id=$1 FOR UPDATE%'`, pid).Scan(&waiting))
		if waiting >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.t.Fatalf("timed out waiting for %d writers to queue on the period lock", n)
}

func (b *jvRaceBlocker) release() {
	b.t.Helper()
	require.NoError(b.t, b.tx.Commit(context.Background()))
}

// jvRace runs a and b concurrently. With a period to block, both queue on its
// lock (a arrives first, then b) and are released together; without one they
// start at the same instant.
func jvRace(t *testing.T, s *jvSuite, blockPeriod int64, a, b func() error) (errA, errB error) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(2)
	if blockPeriod != 0 {
		blocker := jvBlockPeriod(t, s.pool, blockPeriod)
		go func() { defer wg.Done(); errA = a() }()
		blocker.waitForWaiters(1)
		go func() { defer wg.Done(); errB = b() }()
		blocker.waitForWaiters(2)
		blocker.release()
	} else {
		start := make(chan struct{})
		go func() { defer wg.Done(); <-start; errA = a() }()
		go func() { defer wg.Done(); <-start; errB = b() }()
		close(start)
	}
	wg.Wait()
	return errA, errB
}

// requireRaceLoser: the losing operation reports a domain error, never a raw
// database error such as 40001.
func requireRaceLoser(t *testing.T, err error, allowed ...error) {
	t.Helper()
	require.Error(t, err)
	for _, want := range allowed {
		if errors.Is(err, want) {
			return
		}
	}
	require.Failf(t, "unexpected loser error", "%v is none of %v", err, allowed)
}

// TestJournalVoidReverseRaceVoidVsReverse: a void and a reverse of the same
// entry run concurrently, 12 rounds blocked on the period lock (arrival order
// alternates, so both orders are exercised) and 12 rounds free-running. Exactly
// one succeeds; the other returns ErrConcurrentUpdate, ErrAlreadyReversed (void
// after the reversal committed) or ErrInvalidStatus (reverse after the void
// committed), never a raw database error; and the ledger ends either VOID with
// no reversal or POSTED with exactly one reversal, with one audit row.
func TestJournalVoidReverseRaceVoidVsReverse(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")

	winners := map[string]int{}
	loserErrs := map[string]int{}
	round := func(i int, blocked bool) {
		orig := s.post(pid, m, "MANUAL")
		beforeReversals := s.reversals()
		doVoid := func() error { return s.void(orig.ID, "race") }
		doReverse := func() error { _, err := s.reverse(orig.ID); return err }

		var block int64
		if blocked {
			block = pid
		}
		var voidErr, reverseErr error
		if i%2 == 0 {
			voidErr, reverseErr = jvRace(t, s, block, doVoid, doReverse)
		} else {
			reverseErr, voidErr = jvRace(t, s, block, doReverse, doVoid)
		}

		allowed := []error{shared.ErrConcurrentUpdate, shared.ErrAlreadyReversed, shared.ErrInvalidStatus}
		gotReversals := s.reversals() - beforeReversals
		switch {
		case voidErr == nil && reverseErr != nil:
			winners["void"]++
			requireRaceLoser(t, reverseErr, allowed...)
			loserErrs[fmt.Sprintf("reverse:%v", reverseErr)]++
			require.Equal(t, "VOID", s.status(orig.ID))
			require.Zero(t, gotReversals, "void won: no reversal")
		case reverseErr == nil && voidErr != nil:
			winners["reverse"]++
			requireRaceLoser(t, voidErr, allowed...)
			loserErrs[fmt.Sprintf("void:%v", voidErr)]++
			require.Equal(t, "POSTED", s.status(orig.ID))
			require.Equal(t, 1, gotReversals, "reverse won: exactly one reversal")
		default:
			require.Failf(t, "exactly one operation must succeed", "round %d blocked=%v void=%v reverse=%v", i, blocked, voidErr, reverseErr)
		}
		require.Equal(t, 1, s.audits("journal.void", orig.ID)+s.audits("journal.reverse", orig.ID), "one audit row for the winner only")
	}

	for i := 0; i < 12; i++ {
		round(i, true)
	}
	require.Positive(t, winners["void"], "void won at least one blocked round")
	require.Positive(t, winners["reverse"], "reverse won at least one blocked round")
	for i := 0; i < 12; i++ {
		round(i, false)
	}
	t.Logf("winners=%v losers=%v", winners, loserErrs)
}

// TestJournalVoidReverseRaceTwoReversals: two concurrent reversals of one
// entry (6 rounds blocked on the period lock, 6 free-running) leave exactly one
// reversal entry; the loser returns ErrConcurrentUpdate or ErrAlreadyReversed.
func TestJournalVoidReverseRaceTwoReversals(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")

	for i := 0; i < 12; i++ {
		orig := s.post(pid, m, "MANUAL")
		before := s.reversals()
		linksBefore := s.count(`SELECT COUNT(*) FROM source_links WHERE module='MANUAL:REVERSAL'`)
		doReverse := func() error { _, err := s.reverse(orig.ID); return err }
		var block int64
		if i < 6 {
			block = pid
		}
		errA, errB := jvRace(t, s, block, doReverse, doReverse)

		succeeded := 0
		for _, err := range []error{errA, errB} {
			if err == nil {
				succeeded++
				continue
			}
			requireRaceLoser(t, err, shared.ErrConcurrentUpdate, shared.ErrAlreadyReversed)
		}
		require.Equal(t, 1, succeeded, "round %d: exactly one reversal wins: %v / %v", i, errA, errB)
		require.Equal(t, 1, s.reversals()-before, "round %d: exactly one reversal entry", i)
		require.Equal(t, 1, s.count(`SELECT COUNT(*) FROM source_links WHERE module='MANUAL:REVERSAL'`)-linksBefore, "round %d: one reversal link", i)
		require.Equal(t, "POSTED", s.status(orig.ID))
		require.Equal(t, 1, s.audits("journal.reverse", orig.ID))
	}
}

// TestJournalVoidReverseClosedPeriodNextOpen: reversing an entry whose ledger
// period is CLOSED posts into the next OPEN period (skipping a CLOSED one in
// between), dated that period's first day. Voiding it is refused.
func TestJournalVoidReverseClosedPeriodNextOpen(t *testing.T) {
	s := newJVSuite(t)
	m0, m1, m2 := jvMonth(0), jvMonth(1), jvMonth(2)
	p0 := s.period(m0, "OPEN", "OPEN")
	s.period(m1, "CLOSED", "SOFT_CLOSED") // not a valid target
	p2 := s.period(m2, "OPEN", "OPEN")

	orig := s.post(p0, m0, "MANUAL")
	s.exec(`UPDATE periods SET status='CLOSED' WHERE id=$1`, p0)

	before := s.counts()
	require.ErrorIs(t, s.void(orig.ID, "closed"), shared.ErrInvalidPeriod, "a CLOSED period cannot be voided into")
	require.Equal(t, before, s.counts())

	rev, err := s.reverse(orig.ID)
	require.NoError(t, err)

	var revPeriod int64
	var revDate time.Time
	s.scan(&revPeriod, `SELECT period_id FROM journal_entries WHERE id=$1`, rev.ID)
	s.scan(&revDate, `SELECT date FROM journal_entries WHERE id=$1`, rev.ID)
	require.Equal(t, p2, revPeriod, "the next OPEN period, not the CLOSED one between")
	require.True(t, revDate.Equal(m2), "dated the first day of the target period: %v", revDate)
	require.Equal(t, "POSTED", s.status(orig.ID))
	require.Equal(t, map[int64]jvLine{s.debitAcct: {credit: 10000}, s.creditAcct: {debit: 10000}}, s.lines(rev.ID))
	require.Equal(t, 1, s.audits("journal.reverse", orig.ID))
}

// TestJournalVoidReverseTargetPeriodGuard: when the next OPEN target period has
// no accounting_periods row the reversal fails closed with ErrInvalidPeriod
// and inserts nothing; a month that the company has hard-closed is no target,
// so without a later one there is none.
func TestJournalVoidReverseTargetPeriodGuard(t *testing.T) {
	t.Run("no accounting_periods row", func(t *testing.T) {
		s := newJVSuite(t)
		m0, m1 := jvMonth(0), jvMonth(1)
		p0 := s.period(m0, "OPEN", "OPEN")
		s.period(m1, "OPEN", "") // target without a close-management row

		orig := s.post(p0, m0, "MANUAL")
		s.exec(`UPDATE periods SET status='CLOSED' WHERE id=$1`, p0)

		before := s.counts()
		_, err := s.reverse(orig.ID)
		require.ErrorIs(t, err, shared.ErrInvalidPeriod)
		require.Equal(t, before, s.counts(), "nothing inserted: no entry, lines, link or audit row")
		require.Equal(t, "POSTED", s.status(orig.ID))
		require.Zero(t, s.reversals())
	})

	t.Run("hard closed target", func(t *testing.T) {
		s := newJVSuite(t)
		m0, m1 := jvMonth(0), jvMonth(1)
		p0 := s.period(m0, "OPEN", "OPEN")
		s.period(m1, "OPEN", "HARD_CLOSED")

		orig := s.post(p0, m0, "MANUAL")
		s.exec(`UPDATE periods SET status='CLOSED' WHERE id=$1`, p0)

		before := s.counts()
		_, err := s.reverse(orig.ID)
		require.ErrorIs(t, err, shared.ErrInvalidPeriod)
		require.Equal(t, before, s.counts())
		require.Zero(t, s.reversals())
	})

	t.Run("no open period after", func(t *testing.T) {
		s := newJVSuite(t)
		m0 := jvMonth(0)
		p0 := s.period(m0, "OPEN", "OPEN")
		orig := s.post(p0, m0, "MANUAL")
		s.exec(`UPDATE periods SET status='CLOSED' WHERE id=$1`, p0)

		before := s.counts()
		_, err := s.reverse(orig.ID)
		require.ErrorIs(t, err, shared.ErrInvalidPeriod)
		require.Equal(t, before, s.counts())
	})
}

// balanceOf returns the debit/credit that accounts.ListBalances (Trial Balance,
// Balance Sheet, Cash Flow) reports for one account. The scope is the suite's
// company: both accounts and every line it posts belong to it.
func (s *jvSuite) balanceOf(accountID int64) (debit, credit float64) {
	s.t.Helper()
	rows, err := accounts.NewRepository(s.pool).ListBalances(context.Background(), reports.BalanceScope{CompanyID: s.companyID})
	require.NoError(s.t, err)
	for _, b := range rows {
		if b.ID == accountID {
			return b.Debit, b.Credit
		}
	}
	s.t.Fatalf("account %d missing from ListBalances (accounts without lines must stay listed)", accountID)
	return 0, 0
}

// TestJournalVoidReverseListBalances: Trial Balance, Balance Sheet and Cash Flow
// read ListBalances, which counts POSTED lines only. A void removes the entry's
// effect at once; a reversal leaves both entries POSTED and nets to zero.
func TestJournalVoidReverseListBalances(t *testing.T) {
	s := newJVSuite(t)
	m := jvMonth(0)
	pid := s.period(m, "OPEN", "OPEN")

	dr, cr := s.balanceOf(s.debitAcct)
	require.Zero(t, dr)
	require.Zero(t, cr)

	voided := s.post(pid, m, "MANUAL")
	dr, cr = s.balanceOf(s.debitAcct)
	require.InDelta(t, 100, dr, 0.001)
	require.Zero(t, cr)
	require.NoError(t, s.void(voided.ID, "typo"))
	for _, acct := range []int64{s.debitAcct, s.creditAcct} {
		dr, cr = s.balanceOf(acct)
		require.Zero(t, dr, "voided journal must not count (account %d)", acct)
		require.Zero(t, cr, "voided journal must not count (account %d)", acct)
	}

	reversed := s.post(pid, m, "MANUAL")
	_, err := s.reverse(reversed.ID)
	require.NoError(t, err)
	dr, cr = s.balanceOf(s.debitAcct)
	require.InDelta(t, 100, dr, 0.001)
	require.InDelta(t, 100, cr, 0.001)
	require.InDelta(t, 0, dr-cr, 0.001, "reversal nets the debit account to zero")
	dr, cr = s.balanceOf(s.creditAcct)
	require.InDelta(t, 0, dr-cr, 0.001, "reversal nets the credit account to zero")
}
