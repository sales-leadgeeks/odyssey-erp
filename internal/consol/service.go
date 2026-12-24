package consol

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
)

// DBRepository defines the required persistence behaviour for the service.
type DBRepository interface {
	fxRepository
	GetGroup(ctx context.Context, groupID int64) (string, string, error)
	Members(ctx context.Context, groupID int64) ([]MemberRow, error)
	WithoutCompany(ctx context.Context, periodCode string) (int64, error)
	ClosingBalances(ctx context.Context, groupID int64, companies []int64, periodCode string) ([]ConsolBalanceByTypeQueryRow, error)
}

// Service orchestrates consolidation operations.
type Service struct {
	repo DBRepository
	now  func() time.Time
}

// NewService constructs a consolidation service instance.
func NewService(repo DBRepository) *Service {
	return &Service{repo: repo, now: time.Now}
}

// WithClock overrides the clock for deterministic tests.
func (s *Service) WithClock(clock func() time.Time) {
	if clock != nil {
		s.now = clock
	}
}

// Check says what keeps the statements of a group from being complete: missing rates,
// accounts without a group account and journals without a company.
func (s *Service) Check(ctx context.Context, groupID int64, period string) ([]string, error) {
	m, err := chosen(ctx, s.repo, groupID, period, nil, func(q fx.Quote) float64 { return min(q.Closing, q.Average) })
	var rates *MissingRatesError
	if err != nil && !errors.As(err, &rates) {
		return nil, err
	}
	problems, err := s.repo.Unmapped(ctx, groupID, m.companies, period, false)
	if err != nil {
		return nil, err
	}
	if rates != nil {
		problems = append([]string{rates.UserMessage()}, problems...)
	}
	lost, err := s.repo.WithoutCompany(ctx, period)
	if lost > 0 {
		problems = append(problems, fmt.Sprintf("%d jurnal tidak menyebut perusahaannya, jadi tidak ada dalam laporan grup mana pun / %d journals do not say whose they are, so no statement of a group has them", lost, lost))
	}
	return problems, err
}

// GetConsolidatedTB makes the trial balance on the last day of a period, at its closing
// rates.
func (s *Service) GetConsolidatedTB(ctx context.Context, filter Filters) (TrialBalance, error) {
	if s == nil || s.repo == nil {
		return TrialBalance{}, errors.New("consol: service not initialised")
	}
	if err := checkFilters(filter.GroupID, filter.Period); err != nil {
		return TrialBalance{}, err
	}
	name, _, err := s.repo.GetGroup(ctx, filter.GroupID)
	if err != nil {
		return TrialBalance{}, err
	}
	m, err := chosen(ctx, s.repo, filter.GroupID, filter.Period, filter.Entities, func(q fx.Quote) float64 { return q.Closing })
	if err != nil {
		return TrialBalance{}, err
	}
	all, err := s.repo.Members(ctx, filter.GroupID)
	if err != nil {
		return TrialBalance{}, err
	}
	rows, err := s.repo.ClosingBalances(ctx, filter.GroupID, m.companies, filter.Period)
	if err != nil {
		return TrialBalance{}, err
	}
	tb := TrialBalance{Filters: filter, GroupName: name, ReportingCCY: m.currency, PeriodDisplay: filter.Period}
	if tb.Warnings, err = s.repo.Unmapped(ctx, filter.GroupID, m.companies, filter.Period, false); err != nil {
		return TrialBalance{}, err
	}
	tb.Totals = Totals{Mixed: m.mixed, Refreshed: s.now().UTC()}
	var size float64
	var debits parts // the balances of a member add up to zero, so its debits are its size
	for _, row := range rows {
		a, ok, err := m.of(row)
		if err != nil {
			return TrialBalance{}, err
		}
		if !ok {
			continue
		}
		tb.Totals.Local += a.local
		tb.Totals.Group += a.group
		for _, share := range a.members {
			share.LocalAmount = max(share.LocalAmount, 0)
			debits.add([]MemberShare{share}, 1)
			size += share.LocalAmount
		}
		tb.Lines = append(tb.Lines, GroupAccountBalance{GroupAccountID: row.GroupAccountID, GroupAccountCode: row.GroupAccountCode, GroupAccountName: row.GroupAccountName, LocalAmount: a.local, GroupAmount: a.group, Members: a.members})
	}
	tb.Totals.Balanced = balances(tb.Totals.Group, size)
	tb.Contributions = debits.list()
	for _, member := range all {
		tb.Members = append(tb.Members, Member(member))
	}
	return tb, nil
}
