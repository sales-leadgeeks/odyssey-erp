package journals

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repeats are journals that come again every month. They say what is due; somebody looks at it and posts it.
type Repeats struct {
	pool     *pgxpool.Pool
	journals *Service
}

// NewRepeats returns the service.
func NewRepeats(pool *pgxpool.Pool, journals *Service) *Repeats {
	return &Repeats{pool: pool, journals: journals}
}

var (
	errRepeatNotFound = fmt.Errorf("journals: repetition: %w", internalShared.ErrNotFound)
	errMonthDone      = internalShared.NewValidationError("", "Bulan ini sudah selesai, atau belum waktunya / This month is done already, or not due yet")
)

func refuse(text string) error { return internalShared.NewValidationError("", text) }

// Terms are what somebody says about a repetition.
type Terms struct {
	Name string
	Day  int
	Last time.Time // the last month, zero for no end
}

func (t Terms) check(first time.Time) (Terms, error) {
	t.Name = strings.TrimSpace(t.Name)
	switch {
	case t.Name == "" || utf8.RuneCountInString(t.Name) > 200:
		return t, refuse("Beri nama, paling banyak 200 huruf / Give it a name, at most 200 letters")
	case t.Day < 1 || t.Day > 31:
		return t, refuse("Pilih hari antara 1 dan 31 / Choose a day between 1 and 31")
	case !t.Last.IsZero() && t.Last.Before(first):
		return t, refuse("Bulan terakhir sebelum yang pertama / The last month is before the first one")
	}
	return t, nil
}

func monthOf(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// Overview returns the months that wait, and all repetitions of a company.
func (s *Repeats) Overview(ctx context.Context, companyID int64) ([]sqlc.JournalRepeatsDueRow, []sqlc.JournalRepeatsRow, error) {
	q := sqlc.New(s.pool)
	due, err := q.JournalRepeatsDue(ctx, companyID)
	if err != nil {
		return nil, nil, err
	}
	all, err := q.JournalRepeats(ctx, companyID)
	return due, all, err
}

// change locks a repetition and does something with it.
func (s *Repeats) change(ctx context.Context, companyID, actorID, id int64, action string, do func(tx pgx.Tx, q *sqlc.Queries, now sqlc.JournalRepeatForUpdateRow) (map[string]any, error)) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		now, err := q.JournalRepeatForUpdate(ctx, sqlc.JournalRepeatForUpdateParams{ID: id, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errRepeatNotFound
		}
		if err != nil {
			return err
		}
		meta, err := do(tx, q, now)
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, id, action, meta)
	})
}

func record(ctx context.Context, tx pgx.Tx, companyID, actorID, id int64, action string, meta map[string]any) error {
	return internalShared.RecordAudit(ctx, tx, internalShared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "journal.repeat." + action, Entity: "journal_repeat", EntityID: fmt.Sprint(id), Meta: meta})
}

// due answers the day of a month that waits.
func due(ctx context.Context, q *sqlc.Queries, companyID, id int64, month time.Time) (time.Time, error) {
	on, err := q.JournalRepeatMonthDue(ctx, sqlc.JournalRepeatMonthDueParams{RepeatID: id, CompanyID: companyID, Month: day(month)})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, errMonthDone
	}
	return on.Time, err
}

// Make lets an entry that somebody has posted by hand come again. The entry is that of its own month.
func (s *Repeats) Make(ctx context.Context, companyID, actorID, entryID int64, terms Terms) (id int64, err error) {
	entry, err := s.journals.Get(ctx, companyID, entryID)
	if err != nil {
		return 0, err
	}
	if entry.Status != JournalStatusPosted || entry.SourceModule != manualSourceModule {
		return 0, refuse("Hanya jurnal manual yang berlaku yang dapat diulang / Only a posted manual journal can be repeated")
	}
	first := monthOf(entry.Date)
	if first.AddDate(1, 0, 0).Before(monthOf(internalShared.BusinessToday())) {
		return 0, refuse("Jurnal ini lebih dari setahun yang lalu; pakai yang lebih baru / This journal is more than a year old; use a later one")
	}
	if terms, err = terms.check(first); err != nil {
		return 0, err
	}
	memo := string([]rune(entry.Memo)[:min(500, utf8.RuneCountInString(entry.Memo))])
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if id, err = q.AddJournalRepeat(ctx, sqlc.AddJournalRepeatParams{CompanyID: companyID, Name: terms.Name, Memo: memo, Day: int32(terms.Day), FirstMonth: day(first), LastMonth: day(terms.Last), CreatedBy: actorID}); err != nil {
			return err
		}
		if _, err := q.CopyLinesToJournalRepeat(ctx, sqlc.CopyLinesToJournalRepeatParams{CompanyID: companyID, RepeatID: id, JeID: entryID}); err != nil {
			return err
		}
		err := q.SettleJournalRepeatMonth(ctx, sqlc.SettleJournalRepeatMonthParams{CompanyID: companyID, RepeatID: id, Month: day(first), JeID: pgtype.Int8{Int64: entryID, Valid: true}, DecidedBy: actorID})
		var taken *pgconn.PgError
		if errors.As(err, &taken) && taken.Code == "23505" {
			return refuse("Jurnal ini sudah berulang / This journal is repeated already")
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, companyID, actorID, id, "create", map[string]any{"name": terms.Name, "day": terms.Day, "entry_id": entryID})
	})
	return id, err
}

// Prefilled is the entry of a month as it would be posted now.
type Prefilled struct {
	Name, Memo string
	Day        time.Time
	Lines      []sqlc.JournalRepeatLinesRow
}

// Open returns the entry of a month that waits.
func (s *Repeats) Open(ctx context.Context, companyID, id int64, month time.Time) (Prefilled, error) {
	q := sqlc.New(s.pool)
	now, err := q.JournalRepeatForUpdate(ctx, sqlc.JournalRepeatForUpdateParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Prefilled{}, errRepeatNotFound
	}
	if err != nil {
		return Prefilled{}, err
	}
	on, err := due(ctx, q, companyID, id, month)
	if err != nil {
		return Prefilled{}, err
	}
	lines, err := q.JournalRepeatLines(ctx, sqlc.JournalRepeatLinesParams{RepeatID: id, CompanyID: companyID})
	return Prefilled{Name: now.Name, Memo: now.Memo, Day: on, Lines: lines}, err
}

// Post posts the entry of a month, once. remember takes over its lines for the months that follow.
func (s *Repeats) Post(ctx context.Context, companyID, actorID, id int64, month time.Time, input PostingInput, remember bool) (entry JournalEntry, err error) {
	err = s.change(ctx, companyID, actorID, id, "post", func(tx pgx.Tx, q *sqlc.Queries, _ sqlc.JournalRepeatForUpdateRow) (map[string]any, error) {
		if _, err := due(ctx, q, companyID, id, month); err != nil {
			return nil, err
		}
		input.CompanyID, input.PostedBy, input.SourceModule, input.SourceID = companyID, actorID, manualSourceModule, uuid.New()
		if entry, err = s.journals.PostJournalInTx(ctx, tx, input); err != nil {
			return nil, err
		}
		if err := q.SettleJournalRepeatMonth(ctx, sqlc.SettleJournalRepeatMonthParams{CompanyID: companyID, RepeatID: id, Month: day(month), JeID: pgtype.Int8{Int64: entry.ID, Valid: true}, DecidedBy: actorID}); err != nil {
			return nil, err
		}
		if remember {
			if _, err := q.CopyLinesToJournalRepeat(ctx, sqlc.CopyLinesToJournalRepeatParams{CompanyID: companyID, RepeatID: id, JeID: entry.ID}); err != nil {
				return nil, err
			}
		}
		return map[string]any{"month": month.Format("2006-01"), "entry_id": entry.ID, "lines_changed": remember}, nil
	})
	return entry, err
}

// Skip says that there is no entry in a month, and why.
func (s *Repeats) Skip(ctx context.Context, companyID, actorID, id int64, month time.Time, why string) error {
	if why = strings.TrimSpace(why); why == "" || utf8.RuneCountInString(why) > 500 {
		return refuse("Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 letters")
	}
	return s.change(ctx, companyID, actorID, id, "skip", func(_ pgx.Tx, q *sqlc.Queries, _ sqlc.JournalRepeatForUpdateRow) (map[string]any, error) {
		if _, err := due(ctx, q, companyID, id, month); err != nil {
			return nil, err
		}
		return map[string]any{"month": month.Format("2006-01"), "reason": why}, q.SettleJournalRepeatMonth(ctx, sqlc.SettleJournalRepeatMonthParams{CompanyID: companyID, RepeatID: id, Month: day(month), Skipped: pgtype.Text{String: why, Valid: true}, DecidedBy: actorID})
	})
}

// Change changes the name, the day and the end.
func (s *Repeats) Change(ctx context.Context, companyID, actorID, id int64, terms Terms) error {
	return s.change(ctx, companyID, actorID, id, "change", func(_ pgx.Tx, q *sqlc.Queries, now sqlc.JournalRepeatForUpdateRow) (map[string]any, error) {
		terms, err := terms.check(now.FirstMonth.Time)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": terms.Name, "day": terms.Day}, q.ChangeJournalRepeat(ctx, sqlc.ChangeJournalRepeatParams{ID: id, CompanyID: companyID, Name: terms.Name, Day: int32(terms.Day), LastMonth: day(terms.Last)})
	})
}

// Stop ends a repetition, or lets it go on. The months in between do not wait then.
func (s *Repeats) Stop(ctx context.Context, companyID, actorID, id int64, stop bool) error {
	action := map[bool]string{true: "stop", false: "resume"}[stop]
	return s.change(ctx, companyID, actorID, id, action, func(_ pgx.Tx, q *sqlc.Queries, _ sqlc.JournalRepeatForUpdateRow) (map[string]any, error) {
		if !stop {
			if err := q.SkipStoppedMonths(ctx, sqlc.SkipStoppedMonthsParams{ID: id, CompanyID: companyID, DecidedBy: actorID}); err != nil {
				return nil, err
			}
		}
		return nil, q.StopJournalRepeat(ctx, sqlc.StopJournalRepeatParams{ID: id, CompanyID: companyID, Stop: stop})
	})
}
