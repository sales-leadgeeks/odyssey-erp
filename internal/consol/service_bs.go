package consol

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
)

type BalanceSheetFilters struct {
	GroupID  int64
	Period   string
	Entities []int64
	FxOn     bool
}

type BalanceSheetLine struct {
	AccountCode string
	AccountName string
	LocalAmount float64
	GroupAmount float64
	Section     string
}

type BalanceSheetTotals struct {
	Assets     float64
	LiabEquity float64
	Balanced   bool
	Currency   string // of the group
	Mixed      bool   // the members use several currencies, so local amounts have no sum
}

type BalanceSheetContribution struct {
	EntityName  string
	GroupAmount float64
	Percent     float64
}

type BalanceSheetReport struct {
	GroupName     string
	Filters       BalanceSheetFilters
	Assets        []BalanceSheetLine
	LiabilitiesEq []BalanceSheetLine
	Totals        BalanceSheetTotals
	Contributions []BalanceSheetContribution
}

type BalanceSheetRepository interface {
	fxRepository
	ClosingBalances(ctx context.Context, groupID int64, companies []int64, periodCode string) ([]ConsolBalanceByTypeQueryRow, error)
}

type BalanceSheetService struct {
	repo BalanceSheetRepository
}

func NewBalanceSheetService(repo BalanceSheetRepository) *BalanceSheetService {
	return &BalanceSheetService{repo: repo}
}

// Build makes the balance sheet on the last day of a period. Every amount, the earnings
// included, is translated at the closing rate, so both sides stay equal and no difference
// from translation arises.
func (s *BalanceSheetService) Build(ctx context.Context, filters BalanceSheetFilters) (BalanceSheetReport, []string, error) {
	if s == nil || s.repo == nil {
		return BalanceSheetReport{}, nil, errors.New("consol: balance sheet service not initialised")
	}
	if err := checkFilters(filters.GroupID, filters.Period); err != nil {
		return BalanceSheetReport{}, nil, err
	}
	m, err := chosen(ctx, s.repo, filters.GroupID, filters.Period, filters.Entities, func(q fx.Quote) float64 { return q.Closing })
	if err != nil {
		return BalanceSheetReport{}, nil, err
	}
	rows, err := s.repo.ClosingBalances(ctx, filters.GroupID, m.companies, filters.Period)
	if err != nil {
		return BalanceSheetReport{}, nil, err
	}
	warnings, err := s.repo.Unmapped(ctx, filters.GroupID, m.companies, filters.Period, false)
	if err != nil {
		return BalanceSheetReport{}, nil, err
	}
	report := BalanceSheetReport{GroupName: m.group, Filters: filters}
	report.Filters.FxOn = m.foreign
	report.Totals.Currency, report.Totals.Mixed = m.currency, m.mixed
	earned := BalanceSheetLine{AccountName: Undistributed, Section: "EQUITY"}
	var assets parts
	for _, row := range rows {
		a, ok, err := m.of(row)
		if err != nil {
			return BalanceSheetReport{}, nil, err
		}
		if !ok {
			continue
		}
		line := BalanceSheetLine{AccountCode: row.GroupAccountCode, AccountName: row.GroupAccountName, Section: strings.ToUpper(row.AccountType)}
		switch {
		case line.Section == "ASSET":
			line.LocalAmount, line.GroupAmount = a.local, a.group
			report.Assets = append(report.Assets, line)
			report.Totals.Assets += a.group
			assets.add(a.members, 1)
			continue
		case isResult(line.Section):
			earned.LocalAmount -= a.local
			earned.GroupAmount -= a.group
		default: // positive when it is a credit
			line.LocalAmount, line.GroupAmount = 0-a.local, 0-a.group
			report.LiabilitiesEq = append(report.LiabilitiesEq, line)
		}
		report.Totals.LiabEquity -= a.group
	}
	sortLines(report.Assets)
	sort.SliceStable(report.LiabilitiesEq, func(i, j int) bool {
		a, b := report.LiabilitiesEq[i], report.LiabilitiesEq[j]
		if a.Section != b.Section {
			return a.Section > b.Section // liabilities before equity
		}
		return a.AccountCode < b.AccountCode
	})
	report.LiabilitiesEq = append(report.LiabilitiesEq, earned)
	report.Totals.Balanced = balances(report.Totals.Assets-report.Totals.LiabEquity, report.Totals.Assets)
	for _, part := range assets.list() {
		report.Contributions = append(report.Contributions, BalanceSheetContribution{EntityName: part.Entity, GroupAmount: part.Amount, Percent: part.Percent})
	}
	if !report.Totals.Balanced {
		warnings = append(warnings, "Kedua sisi neraca ini tidak sama / The two sides of this balance sheet differ")
	}
	return report, warnings, nil
}

func checkFilters(groupID int64, period string) error {
	if groupID <= 0 {
		return errors.New("consol: group id required")
	}
	if _, err := time.Parse("2006-01", period); err != nil {
		return fmt.Errorf("consol: period %q: %w", period, err)
	}
	return nil
}

func sortLines(lines []BalanceSheetLine) {
	sort.SliceStable(lines, func(i, j int) bool {
		return lines[i].AccountCode < lines[j].AccountCode
	})
}
