package consol

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
)

type ProfitLossFilters struct {
	GroupID  int64
	Period   string
	Entities []int64
	FxOn     bool
}

type ProfitLossLine struct {
	AccountCode string
	AccountName string
	LocalAmount float64
	GroupAmount float64
	Section     string
}

type ProfitLossTotals struct {
	Revenue     float64
	COGS        float64
	GrossProfit float64
	Opex        float64
	NetIncome   float64
	Currency    string // of the group
	Mixed       bool   // see BalanceSheetTotals
}

type ProfitLossContribution struct {
	EntityName  string
	GroupAmount float64
	Percent     float64
}

type ProfitLossReport struct {
	GroupName     string
	Filters       ProfitLossFilters
	Lines         []ProfitLossLine
	Totals        ProfitLossTotals
	Contributions []ProfitLossContribution
}

type ProfitLossRepository interface {
	fxRepository
	ConsolBalancesByType(ctx context.Context, groupID int64, companies []int64, periodCode string) ([]ConsolBalanceByTypeQueryRow, error)
}

type ProfitLossService struct {
	repo ProfitLossRepository
}

func NewProfitLossService(repo ProfitLossRepository) *ProfitLossService {
	return &ProfitLossService{repo: repo}
}

// Build makes the profit and loss of a period, at its average rates.
func (s *ProfitLossService) Build(ctx context.Context, filters ProfitLossFilters) (ProfitLossReport, []string, error) {
	if s == nil || s.repo == nil {
		return ProfitLossReport{}, nil, errors.New("consol: profit loss service not initialised")
	}
	if err := checkFilters(filters.GroupID, filters.Period); err != nil {
		return ProfitLossReport{}, nil, err
	}
	m, err := chosen(ctx, s.repo, filters.GroupID, filters.Period, filters.Entities, func(q fx.Quote) float64 { return q.Average })
	if err != nil {
		return ProfitLossReport{}, nil, err
	}
	rows, err := s.repo.ConsolBalancesByType(ctx, filters.GroupID, m.companies, filters.Period)
	if err != nil {
		return ProfitLossReport{}, nil, err
	}
	warnings, err := s.repo.Unmapped(ctx, filters.GroupID, m.companies, filters.Period, true)
	if err != nil {
		return ProfitLossReport{}, nil, err
	}
	report := ProfitLossReport{GroupName: m.group, Filters: filters}
	report.Filters.FxOn = m.foreign
	totals := &report.Totals
	totals.Currency, totals.Mixed = m.currency, m.mixed
	var income parts
	for _, row := range rows {
		if !isResult(row.AccountType) {
			continue
		}
		a, ok, err := m.of(row)
		if err != nil {
			return ProfitLossReport{}, nil, err
		}
		if !ok {
			continue
		}
		line := ProfitLossLine{AccountCode: row.GroupAccountCode, AccountName: row.GroupAccountName, LocalAmount: a.local, GroupAmount: a.group, Section: classifyPLSection(row.AccountType, row.GroupAccountCode)}
		switch line.Section {
		case "REVENUE":
			line.LocalAmount, line.GroupAmount = 0-a.local, 0-a.group
			totals.Revenue += line.GroupAmount
		case "COGS":
			totals.COGS += line.GroupAmount
		default:
			totals.Opex += line.GroupAmount
		}
		report.Lines = append(report.Lines, line)
		income.add(a.members, -1)
	}
	order := map[string]int{"REVENUE": 0, "COGS": 1, "OPEX": 2}
	sort.SliceStable(report.Lines, func(i, j int) bool { return order[report.Lines[i].Section] < order[report.Lines[j].Section] })
	totals.GrossProfit = totals.Revenue - totals.COGS
	totals.NetIncome = totals.GrossProfit - totals.Opex
	for _, part := range income.list() {
		report.Contributions = append(report.Contributions, ProfitLossContribution{EntityName: part.Entity, GroupAmount: part.Amount, Percent: part.Percent})
	}
	return report, warnings, nil
}

func classifyPLSection(accountType, accountCode string) string {
	switch strings.ToUpper(accountType) {
	case "REVENUE", "INCOME":
		return "REVENUE"
	}
	if strings.HasPrefix(accountCode, "5") {
		return "COGS"
	}
	return "OPEX"
}
