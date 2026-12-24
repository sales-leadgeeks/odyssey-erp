package consol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
)

// ledger is a group of Alpha, which keeps its books in the currency of the group, and
// Beta, which may use another.
type ledger struct {
	rows  []ConsolBalanceByTypeQueryRow
	beta  string
	rates map[string]fx.Quote
}

func (l ledger) GroupReportingCurrency(context.Context, int64) (string, error) { return "USD", nil }
func (l ledger) MemberCurrencies(context.Context, int64) (map[int64]string, error) {
	return map[int64]string{1: "USD", 2: l.beta}, nil
}
func (l ledger) FxRateForPeriod(_ context.Context, _ time.Time, pair string) (fx.Quote, error) {
	if quote, ok := l.rates[pair]; ok {
		return quote, nil
	}
	return fx.Quote{}, ErrFxRateNotFound
}
func (l ledger) Unmapped(context.Context, int64, []int64, string, bool) ([]string, error) {
	return nil, nil
}
func (l ledger) WithoutCompany(context.Context, string) (int64, error) { return 2, nil }
func (l ledger) ConsolBalancesByType(context.Context, int64, []int64, string) ([]ConsolBalanceByTypeQueryRow, error) {
	return l.rows, nil
}
func (l ledger) ClosingBalances(context.Context, int64, []int64, string) ([]ConsolBalanceByTypeQueryRow, error) {
	return l.rows, nil
}
func (l ledger) GetGroup(context.Context, int64) (string, string, error) { return "Group", "USD", nil }
func (l ledger) Members(context.Context, int64) ([]MemberRow, error) {
	return []MemberRow{{1, "Alpha", true}, {2, "Beta", true}}, nil
}

func row(code, kind string, alpha, beta float64) ConsolBalanceByTypeQueryRow {
	members, _ := json.Marshal([]map[string]any{{"company_id": 1, "company_name": "Alpha", "local_ccy_amt": alpha}, {"company_id": 2, "company_name": "Beta", "local_ccy_amt": beta}})
	return ConsolBalanceByTypeQueryRow{GroupAccountCode: code, GroupAccountName: code, AccountType: kind, LocalAmount: alpha + beta, MembersJSON: members}
}

// books are balanced for each member. 1900 is a contra account: less than nothing.
func books(beta string, rates map[string]fx.Quote) ledger {
	return ledger{beta: beta, rates: rates, rows: []ConsolBalanceByTypeQueryRow{
		row("1000", "ASSET", 130, 60), row("1900", "ASSET", -10, -5), row("2000", "LIABILITY", -50, 5), row("3000", "EQUITY", -40, -40),
		row("4000", "REVENUE", -100, -50), row("5000", "EXPENSE", 30, 20), row("6000", "EXPENSE", 40, 10),
	}}
}

func TestBalanceSheetHasBothSidesEqual(t *testing.T) {
	report, warnings, err := NewBalanceSheetService(books("USD", nil)).Build(context.Background(), BalanceSheetFilters{GroupID: 1, Period: "2024-01"})
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.Equal(t, []BalanceSheetLine{{"1000", "1000", 190, 190, "ASSET"}, {"1900", "1900", -15, -15, "ASSET"}}, report.Assets)
	require.Equal(t, []BalanceSheetLine{{"2000", "2000", 45, 45, "LIABILITY"}, {"3000", "3000", 80, 80, "EQUITY"}, {"", Undistributed, 50, 50, "EQUITY"}}, report.LiabilitiesEq)
	require.Equal(t, BalanceSheetTotals{Assets: 175, LiabEquity: 175, Balanced: true, Currency: "USD"}, report.Totals)
	require.Len(t, report.Contributions, 2)
	require.Equal(t, "Alpha", report.Contributions[0].EntityName)
	require.InDelta(t, 120.0/175*100, report.Contributions[0].Percent, 1e-9)

	report, _, err = NewBalanceSheetService(books("USD", nil)).Build(context.Background(), BalanceSheetFilters{GroupID: 1, Period: "2024-01", Entities: []int64{2}})
	require.NoError(t, err)
	require.Equal(t, 55.0, report.Totals.Assets)
	require.True(t, report.Totals.Balanced)
	require.Len(t, report.Contributions, 1)
}

func TestMembersAreTranslatedOrThereIsNoStatement(t *testing.T) {
	ctx := context.Background()
	rates := map[string]fx.Quote{"EURUSD": {Average: 2, Closing: 3}}
	sheet, _, err := NewBalanceSheetService(books("EUR", rates)).Build(ctx, BalanceSheetFilters{GroupID: 1, Period: "2024-01"})
	require.NoError(t, err)
	require.Equal(t, 120.0+3*55, sheet.Totals.Assets)
	require.True(t, sheet.Totals.Balanced)
	require.True(t, sheet.Totals.Mixed)
	require.True(t, sheet.Filters.FxOn)
	result, _, err := NewProfitLossService(books("EUR", rates)).Build(ctx, ProfitLossFilters{GroupID: 1, Period: "2024-01"})
	require.NoError(t, err)
	require.Equal(t, ProfitLossTotals{Revenue: 200, COGS: 70, GrossProfit: 130, Opex: 60, NetIncome: 70, Currency: "USD", Mixed: true}, result.Totals)
	require.Len(t, result.Contributions, 2)
	for i, want := range []ProfitLossContribution{{"Beta", 40, 57.142857}, {"Alpha", 30, 42.857143}} {
		got := result.Contributions[i]
		require.Equal(t, fmt.Sprint(want.EntityName, want.GroupAmount), fmt.Sprint(got.EntityName, got.GroupAmount))
		require.InDelta(t, want.Percent, got.Percent, 1e-5)
	}
	trial, err := NewService(books("EUR", rates)).GetConsolidatedTB(ctx, Filters{GroupID: 1, Period: "2024-01"})
	require.NoError(t, err)
	require.True(t, trial.Totals.Balanced)
	require.Equal(t, 130.0+3*60, trial.Lines[0].GroupAmount)

	for name, build := range map[string]func(ledger, []int64) error{
		"balance sheet": func(l ledger, e []int64) error {
			_, _, err := NewBalanceSheetService(l).Build(ctx, BalanceSheetFilters{GroupID: 1, Period: "2024-01", Entities: e})
			return err
		},
		"profit and loss": func(l ledger, e []int64) error {
			_, _, err := NewProfitLossService(l).Build(ctx, ProfitLossFilters{GroupID: 1, Period: "2024-01", Entities: e})
			return err
		},
		"trial balance": func(l ledger, e []int64) error {
			_, err := NewService(l).GetConsolidatedTB(ctx, Filters{GroupID: 1, Period: "2024-01", Entities: e})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var missing *MissingRatesError
			require.ErrorAs(t, build(books("EUR", nil), nil), &missing)
			require.Equal(t, []string{"EURUSD"}, missing.Pairs)
			require.Contains(t, missing.UserMessage(), "The rates EURUSD for 2024-01 are missing")
			require.NoError(t, build(books("EUR", nil), []int64{1}), "Alpha alone needs no rate")
			require.ErrorIs(t, build(books("USD", nil), []int64{3}), ErrNotMember)
		})
	}
	problems, err := NewService(books("EUR", map[string]fx.Quote{"EURUSD": {Closing: 3}})).Check(ctx, 1, "2024-01")
	require.NoError(t, err)
	require.Len(t, problems, 2)
	require.Contains(t, problems[0], "EURUSD", "the average rate is missing")
	require.Contains(t, problems[1], "2 journals do not say whose they are")
}

// TestSmallRatesAreReadTheOtherWayRound: six decimals leave two digits of what a rupiah is
// worth in dollars.
func TestSmallRatesAreReadTheOtherWayRound(t *testing.T) {
	at := func(v float64) fx.Quote { return fx.Quote{Average: v, Closing: v} }
	for name, test := range map[string]struct {
		rates map[string]fx.Quote
		want  float64
	}{
		"both":          {map[string]fx.Quote{"IDRUSD": at(0.000061), "USDIDR": at(16300)}, 60.0 / 16300},
		"only reversed": {map[string]fx.Quote{"USDIDR": at(16300)}, 60.0 / 16300},
		"only small":    {map[string]fx.Quote{"IDRUSD": at(0.000061)}, 60 * 0.000061},
		"large":         {map[string]fx.Quote{"IDRUSD": at(3), "USDIDR": at(2)}, 180},
	} {
		trial, err := NewService(books("IDR", test.rates)).GetConsolidatedTB(context.Background(), Filters{GroupID: 1, Period: "2024-01", Entities: []int64{2}})
		require.NoError(t, err, name)
		require.InDelta(t, test.want, trial.Lines[0].GroupAmount, 1e-12, name)
	}
}

func TestLargeStatementsMayDifferInTheirLastDigit(t *testing.T) {
	require.True(t, balances(0.02, 4_398_772_502_028.64))
	require.False(t, balances(1, 4_398_772_502_028.64))
	require.False(t, balances(0.02, 1000))
}

func TestStatementsNeedAPeriod(t *testing.T) {
	_, _, err := NewBalanceSheetService(books("USD", nil)).Build(context.Background(), BalanceSheetFilters{GroupID: 1, Period: "2024"})
	require.Error(t, err)
	_, _, err = NewProfitLossService(books("USD", nil)).Build(context.Background(), ProfitLossFilters{Period: "2024-01"})
	require.Error(t, err)
	broken := books("USD", nil)
	broken.rows[0].MembersJSON = []byte("{")
	_, _, err = NewBalanceSheetService(broken).Build(context.Background(), BalanceSheetFilters{GroupID: 1, Period: "2024-01"})
	require.Error(t, err, "an account is not left out silently")
	require.False(t, errors.Is(err, ErrNotMember))
}
