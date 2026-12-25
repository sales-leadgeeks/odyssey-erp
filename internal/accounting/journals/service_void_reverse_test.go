package journals

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// vrRepo is a recording fake for void/reverse. Committed state (entry status,
// source links, inserted entries) changes only when the WithTx callback
// succeeds, so tests can assert that a failed operation changed nothing.
type vrRepo struct {
	entry    JournalEntry
	lines    []JournalLine
	periods  map[int64]periods.Period
	next     periods.Period
	nextErr  error
	links    map[string]bool
	errs     map[string]error
	lockedAs map[int64]periods.PeriodStatus // status seen by GetPeriodForUpdate, overriding periods

	hideTxProvider bool

	calls    []string
	inserted []PostingInput
	insLines [][]PostingLineInput
	nextArg  time.Time
	commits  int
	rollback int
}

func linkKey(module string, ref uuid.UUID) string { return module + "|" + ref.String() }

func (r *vrRepo) List(context.Context, int64, ListFilter) ([]JournalEntry, error) { return nil, nil }

func (r *vrRepo) Unassigned(context.Context) (int64, error) { return 0, nil }

func (r *vrRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx := &vrTx{repo: r, status: r.entry.Status, links: map[string]bool{}}
	var txRepo TxRepository = tx
	if r.hideTxProvider {
		txRepo = struct{ TxRepository }{tx}
	}
	if err := fn(ctx, txRepo); err != nil {
		r.rollback++
		return err
	}
	r.commits++
	r.entry.Status = tx.status
	if r.links == nil {
		r.links = map[string]bool{}
	}
	for k := range tx.links {
		r.links[k] = true
	}
	r.inserted = append(r.inserted, tx.inserted...)
	r.insLines = append(r.insLines, tx.insLines...)
	return nil
}

type vrTx struct {
	repo     *vrRepo
	status   JournalStatus
	links    map[string]bool
	inserted []PostingInput
	insLines [][]PostingLineInput
}

func (tx *vrTx) Tx() pgx.Tx { return nil }

func (tx *vrTx) record(call string) error {
	tx.repo.calls = append(tx.repo.calls, call)
	name := call
	for i, c := range call {
		if c == ':' {
			name = call[:i]
			break
		}
	}
	if err, ok := tx.repo.errs[call]; ok {
		return err
	}
	return tx.repo.errs[name]
}

func (tx *vrTx) GetJournalWithLines(_ context.Context, id int64) (JournalEntry, []JournalLine, error) {
	if err := tx.record("GetJournalWithLines"); err != nil {
		return JournalEntry{}, nil, err
	}
	if id != tx.repo.entry.ID {
		return JournalEntry{}, nil, shared.ErrJournalNotFound
	}
	e := tx.repo.entry
	e.Status = tx.status
	return e, append([]JournalLine(nil), tx.repo.lines...), nil
}

func (tx *vrTx) GetPeriodForUpdate(_ context.Context, id int64, _ []int64) (periods.Period, error) {
	if err := tx.record(fmt.Sprintf("GetPeriodForUpdate:%d", id)); err != nil {
		return periods.Period{}, err
	}
	p, ok := tx.repo.periods[id]
	if !ok {
		return periods.Period{}, shared.ErrInvalidPeriod
	}
	if st, ok := tx.repo.lockedAs[id]; ok {
		p.Status = st
	}
	return p, nil
}

func (tx *vrTx) GetNextOpenPeriodAfter(_ context.Context, _ int64, date time.Time) (periods.Period, error) {
	tx.repo.nextArg = date
	if err := tx.record("GetNextOpenPeriodAfter"); err != nil {
		return periods.Period{}, err
	}
	if tx.repo.nextErr != nil {
		return periods.Period{}, tx.repo.nextErr
	}
	return tx.repo.next, nil
}

func (tx *vrTx) SourceLinked(_ context.Context, module string, ref uuid.UUID) (bool, error) {
	if err := tx.record("SourceLinked:" + linkKey(module, ref)); err != nil {
		return false, err
	}
	return tx.repo.links[linkKey(module, ref)] || tx.links[linkKey(module, ref)], nil
}

func (tx *vrTx) TouchJournal(_ context.Context, id int64) error {
	return tx.record(fmt.Sprintf("TouchJournal:%d", id))
}

func (tx *vrTx) UpdateJournalStatus(_ context.Context, id int64, status JournalStatus) error {
	if err := tx.record(fmt.Sprintf("UpdateJournalStatus:%d:%s", id, status)); err != nil {
		return err
	}
	tx.status = status
	return nil
}

func (tx *vrTx) InsertJournalEntry(_ context.Context, in PostingInput) (JournalEntry, error) {
	if err := tx.record("InsertJournalEntry"); err != nil {
		return JournalEntry{}, err
	}
	tx.inserted = append(tx.inserted, in)
	return JournalEntry{ID: 900, Number: 9000, PeriodID: in.PeriodID, Date: in.Date, SourceModule: in.SourceModule, SourceID: in.SourceID, Memo: in.Memo, PostedBy: in.PostedBy, Status: JournalStatusPosted}, nil
}

func (tx *vrTx) InsertJournalLines(_ context.Context, _ int64, lines []PostingLineInput) error {
	if err := tx.record("InsertJournalLines"); err != nil {
		return err
	}
	tx.insLines = append(tx.insLines, lines)
	return nil
}

func (tx *vrTx) LinkSource(_ context.Context, module string, ref uuid.UUID, _ int64) error {
	if err := tx.record("LinkSource:" + linkKey(module, ref)); err != nil {
		return err
	}
	tx.links[linkKey(module, ref)] = true
	return nil
}

type vrAudit struct {
	recordTxErr error
	txLogs      []internalShared.AuditLog
	logs        []internalShared.AuditLog
}

func (a *vrAudit) Record(_ context.Context, log internalShared.AuditLog) error {
	a.logs = append(a.logs, log)
	return nil
}

func (a *vrAudit) RecordTx(_ context.Context, _ pgx.Tx, log internalShared.AuditLog) error {
	if a.recordTxErr != nil {
		return a.recordTxErr
	}
	a.txLogs = append(a.txLogs, log)
	return nil
}

// plainAudit implements only the non-transactional AuditPort.
type plainAudit struct{ logs []internalShared.AuditLog }

func (a *plainAudit) Record(_ context.Context, log internalShared.AuditLog) error {
	a.logs = append(a.logs, log)
	return nil
}

type recGuard struct {
	err   error
	calls []int64
}

func (g *recGuard) EnsurePeriodOpenForPosting(_ context.Context, id int64, _ []int64) error {
	g.calls = append(g.calls, id)
	return g.err
}

func i64(v int64) *int64 { return &v }

var (
	janStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	janEnd   = time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	febStart = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	febEnd   = time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
	entryDay = time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
)

const (
	testEntryID   int64 = 42
	testCompanyID int64 = 7
	testActorID   int64 = 99
)

func newVRRepo(originalStatus periods.PeriodStatus) *vrRepo {
	return &vrRepo{
		entry: JournalEntry{CompanyID: testCompanyID, ID: testEntryID, Number: 420, PeriodID: 10, Date: entryDay, SourceModule: "MANUAL", SourceID: uuid.New(), Status: JournalStatusPosted},
		lines: []JournalLine{
			{ID: 1, JournalID: testEntryID, AccountID: 100, Debit: 250, DimCompanyID: i64(testCompanyID), DimBranchID: i64(2), DimWarehouseID: i64(3), DepartmentID: i64(4), CostCenterID: i64(5)},
			{ID: 2, JournalID: testEntryID, AccountID: 200, Credit: 250, DimCompanyID: i64(testCompanyID), DimBranchID: i64(6), DimWarehouseID: i64(8), DepartmentID: i64(9), CostCenterID: i64(11)},
		},
		periods: map[int64]periods.Period{
			10: {ID: 10, Code: "2026-01", StartDate: janStart, EndDate: janEnd, Status: originalStatus},
			11: {ID: 11, Code: "2026-02", StartDate: febStart, EndDate: febEnd, Status: periods.PeriodStatusOpen},
		},
		next: periods.Period{ID: 11, Code: "2026-02", StartDate: febStart, EndDate: febEnd, Status: periods.PeriodStatusOpen},
		errs: map[string]error{},
	}
}

func reversalKey() string {
	return linkKey("MANUAL:REVERSAL", reversalSourceID(testEntryID))
}

func pgErr(code, constraint string) error {
	return &pgconn.PgError{Code: code, ConstraintName: constraint, Message: "test"}
}

func TestReversalSourceIDIsDeterministic(t *testing.T) {
	want := uuid.NewSHA1(uuid.Nil, []byte("journal-reversal:42"))
	if got := reversalSourceID(42); got != want || reversalSourceID(42) != got {
		t.Fatalf("reversal id not deterministic: %s vs %s", got, want)
	}
	if reversalSourceID(42) == reversalSourceID(43) {
		t.Fatal("different entries must have different reversal ids")
	}
}

func TestVoidJournal(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(r *vrRepo)
		company int64
		wantErr error
	}{
		{name: "posted manual in open period", company: testCompanyID},
		{name: "already void", setup: func(r *vrRepo) { r.entry.Status = JournalStatusVoid }, company: testCompanyID, wantErr: shared.ErrInvalidStatus},
		{name: "closed period", setup: func(r *vrRepo) { r.lockedAs = map[int64]periods.PeriodStatus{10: periods.PeriodStatusClosed} }, company: testCompanyID, wantErr: shared.ErrInvalidPeriod},
		{name: "locked period", setup: func(r *vrRepo) { r.lockedAs = map[int64]periods.PeriodStatus{10: periods.PeriodStatusLocked} }, company: testCompanyID, wantErr: shared.ErrPeriodLocked},
		{name: "non-manual source", setup: func(r *vrRepo) { r.entry.SourceModule = "AR" }, company: testCompanyID, wantErr: shared.ErrInvalidSource},
		{name: "reversal entry", setup: func(r *vrRepo) { r.entry.SourceModule = "MANUAL:REVERSAL" }, company: testCompanyID, wantErr: shared.ErrInvalidSource},
		{name: "already reversed", setup: func(r *vrRepo) { r.links = map[string]bool{reversalKey(): true} }, company: testCompanyID, wantErr: shared.ErrAlreadyReversed},
		{name: "foreign company", setup: func(r *vrRepo) { r.entry.CompanyID = testCompanyID + 1 }, company: testCompanyID, wantErr: shared.ErrJournalNotFound},
		{name: "missing entry", setup: func(r *vrRepo) { r.entry.ID = 1 }, company: testCompanyID, wantErr: shared.ErrJournalNotFound},
		{name: "company zero", company: 0, wantErr: errCompanyRequired},
		{name: "serialization failure on update", setup: func(r *vrRepo) { r.errs["UpdateJournalStatus"] = pgErr("40001", "") }, company: testCompanyID, wantErr: shared.ErrConcurrentUpdate},
		{name: "deadlock on update", setup: func(r *vrRepo) { r.errs["UpdateJournalStatus"] = pgErr("40P01", "") }, company: testCompanyID, wantErr: shared.ErrConcurrentUpdate},
		{name: "serialization failure on period lock", setup: func(r *vrRepo) { r.errs["GetPeriodForUpdate"] = fmt.Errorf("wrapped: %w", pgErr("40001", "")) }, company: testCompanyID, wantErr: shared.ErrConcurrentUpdate},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newVRRepo(periods.PeriodStatusOpen)
			if tc.setup != nil {
				tc.setup(repo)
			}
			startStatus := repo.entry.Status
			audit := &vrAudit{}
			svc := NewService(repo, audit, nil)
			got, err := svc.VoidJournal(context.Background(), VoidInput{EntryID: testEntryID, CompanyID: tc.company, ActorID: testActorID, Reason: "typo"})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
				if repo.entry.Status != startStatus {
					t.Fatalf("status changed to %s on failure", repo.entry.Status)
				}
				if len(audit.txLogs)+len(audit.logs) != 0 {
					t.Fatalf("audit recorded on failure: %+v %+v", audit.txLogs, audit.logs)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Status != JournalStatusVoid || repo.entry.Status != JournalStatusVoid {
				t.Fatalf("expected VOID, got %s / committed %s", got.Status, repo.entry.Status)
			}
			if len(got.Lines) != 2 {
				t.Fatalf("expected lines on returned entry, got %d", len(got.Lines))
			}
			wantCalls := []string{
				"GetJournalWithLines",
				"GetPeriodForUpdate:10",
				"SourceLinked:" + reversalKey(),
				fmt.Sprintf("UpdateJournalStatus:%d:VOID", testEntryID),
			}
			if !reflect.DeepEqual(repo.calls, wantCalls) {
				t.Fatalf("call order\n got %v\nwant %v", repo.calls, wantCalls)
			}
			if len(audit.txLogs) != 1 || len(audit.logs) != 0 {
				t.Fatalf("expected one RecordTx and no Record, got %d / %d", len(audit.txLogs), len(audit.logs))
			}
			log := audit.txLogs[0]
			if log.Action != "journal.void" || log.ActorID != testActorID || log.EntityID != "42" || log.Meta["reason"] != "typo" {
				t.Fatalf("unexpected audit log %+v", log)
			}
		})
	}
}

func TestVoidJournalRecordTxErrorAbortsWithoutStatusChange(t *testing.T) {
	repo := newVRRepo(periods.PeriodStatusOpen)
	auditErr := errors.New("audit down")
	svc := NewService(repo, &vrAudit{recordTxErr: auditErr}, nil)
	_, err := svc.VoidJournal(context.Background(), VoidInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID})
	if !errors.Is(err, auditErr) {
		t.Fatalf("want audit error, got %v", err)
	}
	if repo.entry.Status != JournalStatusPosted || repo.commits != 0 || repo.rollback != 1 {
		t.Fatalf("expected rollback with POSTED status, got %s commits=%d rollbacks=%d", repo.entry.Status, repo.commits, repo.rollback)
	}
}

func TestVoidJournalAuditFallbacks(t *testing.T) {
	t.Run("non-transactional port records after commit", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		audit := &plainAudit{}
		svc := NewService(repo, audit, nil)
		if _, err := svc.VoidJournal(context.Background(), VoidInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(audit.logs) != 1 || audit.logs[0].Action != "journal.void" || audit.logs[0].At.IsZero() {
			t.Fatalf("expected one post-commit Record with timestamp, got %+v", audit.logs)
		}
	})
	t.Run("transaction without Tx accessor records after commit", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		repo.hideTxProvider = true
		audit := &vrAudit{}
		svc := NewService(repo, audit, nil)
		if _, err := svc.VoidJournal(context.Background(), VoidInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(audit.txLogs) != 0 || len(audit.logs) != 1 {
			t.Fatalf("expected Record fallback, got tx=%d plain=%d", len(audit.txLogs), len(audit.logs))
		}
	})
}

func TestReverseJournal(t *testing.T) {
	tests := []struct {
		name       string
		original   periods.PeriodStatus
		setup      func(r *vrRepo, g *recGuard)
		company    int64
		wantErr    error
		wantPeriod int64
		wantDate   time.Time
		wantCalls  []string
		wantGuard  []int64
	}{
		{
			name: "open period uses original date", original: periods.PeriodStatusOpen, company: testCompanyID,
			wantPeriod: 10, wantDate: entryDay, wantGuard: []int64{10},
			wantCalls: []string{
				"GetJournalWithLines", "GetPeriodForUpdate:10", fmt.Sprintf("TouchJournal:%d", testEntryID),
				"SourceLinked:" + reversalKey(), "InsertJournalEntry", "InsertJournalLines", "LinkSource:" + reversalKey(),
			},
		},
		{
			name: "closed period lands on next open period start", original: periods.PeriodStatusClosed, company: testCompanyID,
			wantPeriod: 11, wantDate: febStart, wantGuard: []int64{11},
			wantCalls: []string{
				"GetJournalWithLines", "GetPeriodForUpdate:10", fmt.Sprintf("TouchJournal:%d", testEntryID),
				"SourceLinked:" + reversalKey(), "GetNextOpenPeriodAfter", "GetPeriodForUpdate:11",
				"InsertJournalEntry", "InsertJournalLines", "LinkSource:" + reversalKey(),
			},
		},
		{name: "locked period", original: periods.PeriodStatusLocked, company: testCompanyID, wantErr: shared.ErrPeriodLocked},
		{name: "already void", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.entry.Status = JournalStatusVoid }, wantErr: shared.ErrInvalidStatus},
		{name: "non-manual source", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.entry.SourceModule = "AP" }, wantErr: shared.ErrInvalidSource},
		{name: "reversal of a reversal", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.entry.SourceModule = "MANUAL:REVERSAL" }, wantErr: shared.ErrInvalidSource},
		{name: "already reversed", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.links = map[string]bool{reversalKey(): true} }, wantErr: shared.ErrAlreadyReversed},
		{name: "hard-closed target", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(_ *vrRepo, g *recGuard) { g.err = closepkg.ErrPeriodHardClosed }, wantErr: shared.ErrPeriodLocked},
		{name: "guard without close row", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(_ *vrRepo, g *recGuard) { g.err = fmt.Errorf("load: %w", pgx.ErrNoRows) }, wantErr: shared.ErrInvalidPeriod},
		{name: "target no longer open when locked", original: periods.PeriodStatusClosed, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) {
			r.lockedAs = map[int64]periods.PeriodStatus{11: periods.PeriodStatusClosed}
		}, wantErr: shared.ErrInvalidPeriod},
		{name: "no next open period", original: periods.PeriodStatusClosed, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.nextErr = shared.ErrInvalidPeriod }, wantErr: shared.ErrInvalidPeriod},
		{name: "foreign company", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.entry.CompanyID = testCompanyID + 1 }, wantErr: shared.ErrJournalNotFound},
		{name: "company zero", original: periods.PeriodStatusOpen, company: 0, wantErr: errCompanyRequired},
		{name: "serialization failure on touch", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.errs["TouchJournal"] = pgErr("40001", "") }, wantErr: shared.ErrConcurrentUpdate},
		{name: "deadlock on touch", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.errs["TouchJournal"] = pgErr("40P01", "") }, wantErr: shared.ErrConcurrentUpdate},
		{name: "serialization failure on original period lock", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.errs["GetPeriodForUpdate:10"] = pgErr("40001", "") }, wantErr: shared.ErrConcurrentUpdate},
		{name: "deadlock on target period lock", original: periods.PeriodStatusClosed, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.errs["GetPeriodForUpdate:11"] = pgErr("40P01", "") }, wantErr: shared.ErrConcurrentUpdate},
		{name: "unique violation on source link", original: periods.PeriodStatusOpen, company: testCompanyID, setup: func(r *vrRepo, _ *recGuard) { r.errs["LinkSource"] = pgErr("23505", "uq_source_links") }, wantErr: shared.ErrAlreadyReversed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newVRRepo(tc.original)
			guard := &recGuard{}
			if tc.setup != nil {
				tc.setup(repo, guard)
			}
			audit := &vrAudit{}
			svc := NewService(repo, audit, guard)
			got, err := svc.ReverseJournal(context.Background(), ReverseInput{EntryID: testEntryID, CompanyID: tc.company, ActorID: testActorID})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
				if len(repo.inserted) != 0 || len(repo.links) > 0 && tc.name != "already reversed" {
					t.Fatalf("nothing may be committed on failure: inserted=%d links=%v", len(repo.inserted), repo.links)
				}
				if len(audit.txLogs)+len(audit.logs) != 0 {
					t.Fatalf("audit recorded on failure")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(repo.calls, tc.wantCalls) {
				t.Fatalf("call order\n got %v\nwant %v", repo.calls, tc.wantCalls)
			}
			if !reflect.DeepEqual(guard.calls, tc.wantGuard) {
				t.Fatalf("guard calls %v, want %v", guard.calls, tc.wantGuard)
			}
			if tc.original == periods.PeriodStatusClosed && !repo.nextArg.Equal(janEnd.AddDate(0, 0, 1)) {
				t.Fatalf("next open period searched from %v", repo.nextArg)
			}
			if len(repo.inserted) != 1 {
				t.Fatalf("expected one inserted entry, got %d", len(repo.inserted))
			}
			in := repo.inserted[0]
			if in.PeriodID != tc.wantPeriod || !in.Date.Equal(tc.wantDate) {
				t.Fatalf("reversal period/date = %d/%v, want %d/%v", in.PeriodID, in.Date, tc.wantPeriod, tc.wantDate)
			}
			if in.SourceModule != "MANUAL:REVERSAL" || in.SourceID != reversalSourceID(testEntryID) || in.PostedBy != testActorID {
				t.Fatalf("unexpected posting header %+v", in)
			}
			if got.ID != 900 || got.SourceModule != "MANUAL:REVERSAL" {
				t.Fatalf("unexpected returned reversal %+v", got)
			}
			wantLines := []PostingLineInput{
				{AccountID: 100, Debit: 0, Credit: 250, CompanyID: i64(testCompanyID), BranchID: i64(2), Warehouse: i64(3), DepartmentID: i64(4), CostCenterID: i64(5)},
				{AccountID: 200, Debit: 250, Credit: 0, CompanyID: i64(testCompanyID), BranchID: i64(6), Warehouse: i64(8), DepartmentID: i64(9), CostCenterID: i64(11)},
			}
			if !reflect.DeepEqual(repo.insLines[0], wantLines) {
				t.Fatalf("reversal lines\n got %+v\nwant %+v", repo.insLines[0], wantLines)
			}
			if len(audit.txLogs) != 1 || len(audit.logs) != 0 {
				t.Fatalf("expected one RecordTx and no Record, got %d / %d", len(audit.txLogs), len(audit.logs))
			}
			log := audit.txLogs[0]
			if log.Action != "journal.reverse" || log.ActorID != testActorID || log.EntityID != "42" || log.Meta["reversal_id"] != int64(900) {
				t.Fatalf("unexpected audit log %+v", log)
			}
		})
	}
}

func TestReverseJournalSecondReversalRejected(t *testing.T) {
	repo := newVRRepo(periods.PeriodStatusOpen)
	svc := NewService(repo, &vrAudit{}, nil)
	in := ReverseInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID}
	if _, err := svc.ReverseJournal(context.Background(), in); err != nil {
		t.Fatalf("first reversal: %v", err)
	}
	if _, err := svc.ReverseJournal(context.Background(), in); !errors.Is(err, shared.ErrAlreadyReversed) {
		t.Fatalf("second reversal: want ErrAlreadyReversed, got %v", err)
	}
	if len(repo.inserted) != 1 {
		t.Fatalf("expected exactly one reversal entry, got %d", len(repo.inserted))
	}
	// A reversed entry can no longer be voided.
	if _, err := svc.VoidJournal(context.Background(), VoidInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID}); !errors.Is(err, shared.ErrAlreadyReversed) {
		t.Fatalf("void after reversal: want ErrAlreadyReversed, got %v", err)
	}
}

func TestReverseJournalRecordTxErrorAbortsWithoutInsert(t *testing.T) {
	repo := newVRRepo(periods.PeriodStatusOpen)
	auditErr := errors.New("audit down")
	svc := NewService(repo, &vrAudit{recordTxErr: auditErr}, nil)
	_, err := svc.ReverseJournal(context.Background(), ReverseInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID})
	if !errors.Is(err, auditErr) {
		t.Fatalf("want audit error, got %v", err)
	}
	if repo.commits != 0 || len(repo.inserted) != 0 || len(repo.links) != 0 {
		t.Fatalf("expected rollback, got commits=%d inserted=%d links=%v", repo.commits, len(repo.inserted), repo.links)
	}
}

func TestReverseJournalOtherUniqueViolationNotMapped(t *testing.T) {
	repo := newVRRepo(periods.PeriodStatusOpen)
	repo.errs["LinkSource"] = pgErr("23505", "some_other_constraint")
	svc := NewService(repo, nil, nil)
	_, err := svc.ReverseJournal(context.Background(), ReverseInput{EntryID: testEntryID, CompanyID: testCompanyID, ActorID: testActorID})
	if err == nil || errors.Is(err, shared.ErrAlreadyReversed) || errors.Is(err, shared.ErrConcurrentUpdate) {
		t.Fatalf("expected raw unique violation, got %v", err)
	}
}

func TestServiceGet(t *testing.T) {
	t.Run("returns entry with lines", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		got, err := NewService(repo, nil, nil).Get(context.Background(), testCompanyID, testEntryID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != testEntryID || len(got.Lines) != 2 {
			t.Fatalf("unexpected entry %+v", got)
		}
	})
	t.Run("foreign company is not found", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		repo.entry.CompanyID = testCompanyID + 1
		if _, err := NewService(repo, nil, nil).Get(context.Background(), testCompanyID, testEntryID); !errors.Is(err, shared.ErrJournalNotFound) {
			t.Fatalf("want ErrJournalNotFound, got %v", err)
		}
	})
	t.Run("missing entry is not found", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		if _, err := NewService(repo, nil, nil).Get(context.Background(), testCompanyID, 1); !errors.Is(err, shared.ErrJournalNotFound) {
			t.Fatalf("want ErrJournalNotFound, got %v", err)
		}
	})
	t.Run("company zero rejected", func(t *testing.T) {
		repo := newVRRepo(periods.PeriodStatusOpen)
		if _, err := NewService(repo, nil, nil).Get(context.Background(), 0, testEntryID); !errors.Is(err, errCompanyRequired) {
			t.Fatalf("want errCompanyRequired, got %v", err)
		}
		if len(repo.calls) != 0 {
			t.Fatalf("no repository call expected, got %v", repo.calls)
		}
	})
}

func TestMapVoidReverseError(t *testing.T) {
	plain := errors.New("boom")
	tests := []struct {
		in   error
		want error
	}{
		{nil, nil},
		{plain, plain},
		{pgErr("40001", ""), shared.ErrConcurrentUpdate},
		{pgErr("40P01", ""), shared.ErrConcurrentUpdate},
		{pgErr("23505", "uq_source_links"), shared.ErrAlreadyReversed},
		{shared.ErrSourceConflict, shared.ErrAlreadyReversed},
	}
	for _, tc := range tests {
		got := mapVoidReverseError(tc.in)
		if tc.want == nil {
			if got != nil {
				t.Fatalf("want nil, got %v", got)
			}
			continue
		}
		if !errors.Is(got, tc.want) {
			t.Fatalf("map(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
	other := pgErr("23505", "uq_other")
	if got := mapVoidReverseError(other); got != other {
		t.Fatalf("other unique violation must pass through, got %v", got)
	}
}

func (*vrTx) SourceEntry(context.Context, string, uuid.UUID) (int64, error) {
	return 0, shared.ErrJournalNotFound
}

func (*vrTx) AssignCompany(context.Context, int64, int64) error { return nil }

func (*vrTx) CheckAccounts(context.Context, []PostingLineInput) error { return nil }
