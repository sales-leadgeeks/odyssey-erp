package journals

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
)

type stubRepo struct {
	period periods.Period
}

func (r stubRepo) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	// In test stub we ignore the wrapper type for simplicity or mock it
	return fn(ctx, stubTx(r))
}

func (r stubRepo) Unassigned(context.Context) (int64, error) { return 0, nil }
func (r stubRepo) List(ctx context.Context, companyID int64, _ ListFilter) ([]JournalEntry, error) {
	return nil, nil
}

// Ensure stubTx implements TxRepository
type stubTx struct {
	period periods.Period
}

func (tx stubTx) InsertJournalEntry(ctx context.Context, in PostingInput) (JournalEntry, error) {
	return JournalEntry{
		ID:           1,
		PeriodID:     in.PeriodID,
		Date:         in.Date,
		SourceModule: in.SourceModule,
		SourceID:     in.SourceID,
		Memo:         in.Memo,
		PostedBy:     in.PostedBy,
		Status:       JournalStatusPosted,
	}, nil
}

func (tx stubTx) InsertJournalLines(ctx context.Context, entryID int64, lines []PostingLineInput) error {
	return nil
}

func (tx stubTx) LinkSource(ctx context.Context, module string, ref uuid.UUID, entryID int64) error {
	return nil
}

func (tx stubTx) GetPeriodForUpdate(ctx context.Context, periodID int64, _ []int64) (periods.Period, error) {
	return tx.period, nil
}

func (tx stubTx) GetNextOpenPeriodAfter(ctx context.Context, _ int64, date time.Time) (periods.Period, error) {
	return periods.Period{}, errors.New("not implemented")
}

func (tx stubTx) GetJournalWithLines(ctx context.Context, entryID int64) (JournalEntry, []JournalLine, error) {
	return JournalEntry{}, nil, errors.New("not implemented")
}

func (tx stubTx) UpdateJournalStatus(ctx context.Context, entryID int64, status JournalStatus) error {
	return nil
}

func (tx stubTx) TouchJournal(ctx context.Context, entryID int64) error {
	return nil
}

func (tx stubTx) SourceLinked(ctx context.Context, module string, ref uuid.UUID) (bool, error) {
	return false, nil
}

type stubGuard struct {
	err error
}

func (g stubGuard) EnsurePeriodOpenForPosting(ctx context.Context, periodID int64, _ []int64) error {
	return g.err
}

func TestPostJournalRejectsHardClosedGuard(t *testing.T) {
	repo := stubRepo{period: periods.Period{
		ID:        1,
		Status:    periods.PeriodStatusOpen,
		StartDate: time.Now().Add(-time.Hour),
		EndDate:   time.Now().Add(time.Hour),
	}}
	service := NewService(repo, nil, stubGuard{err: closepkg.ErrPeriodHardClosed})
	input := PostingInput{
		CompanyID:    1,
		PeriodID:     1,
		Date:         time.Now(),
		SourceModule: "TEST",
		SourceID:     uuid.New(),
		Memo:         "guard",
		PostedBy:     10,
		Lines: []PostingLineInput{
			{AccountID: 1, Debit: 100},
			{AccountID: 2, Credit: 100},
		},
	}
	if _, err := service.PostJournal(context.Background(), input); !errors.Is(err, shared.ErrPeriodLocked) {
		t.Fatalf("expected ErrPeriodLocked, got %v", err)
	}
}

func TestPostJournalAllowsSoftClosedPeriod(t *testing.T) {
	repo := stubRepo{period: periods.Period{
		ID:        1,
		Status:    periods.PeriodStatusClosed,
		StartDate: time.Now().Add(-time.Hour),
		EndDate:   time.Now().Add(time.Hour),
	}}
	service := NewService(repo, nil, nil)
	input := PostingInput{
		CompanyID:    1,
		PeriodID:     1,
		Date:         time.Now(),
		SourceModule: "TEST",
		SourceID:     uuid.New(),
		Memo:         "soft",
		PostedBy:     10,
		Lines: []PostingLineInput{
			{AccountID: 1, Debit: 200},
			{AccountID: 2, Credit: 200},
		},
	}
	if _, err := service.PostJournal(context.Background(), input); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
}

func (stubTx) SourceEntry(context.Context, string, uuid.UUID) (int64, error) {
	return 0, shared.ErrJournalNotFound
}

func (stubTx) AssignCompany(context.Context, int64, int64) error { return nil }

func (stubTx) CheckAccounts(context.Context, []PostingLineInput) error { return nil }
