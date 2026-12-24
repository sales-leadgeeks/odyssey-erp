package reports

import (
	"slices"
	"testing"
	"time"
)

func TestBuildTrialBalance(t *testing.T) {
	accounts := []AccountBalance{
		{Code: "1000", Name: "Cash", Type: "ASSET", Opening: 1000, Debit: 200, Credit: 150},
		{Code: "1001", Name: "Bank", Type: "ASSET", Opening: 500, Debit: 100, Credit: 50},
		{Code: "2000", Name: "Accounts Payable", Type: "LIABILITY", Opening: 0, Debit: 10, Credit: 400},
	}

	tb := BuildTrialBalance(accounts)
	if len(tb.Groups) != 2 {
		t.Fatalf("expected 2 groups, got %d", len(tb.Groups))
	}
	if tb.TotalDebit != 310 {
		t.Fatalf("unexpected total debit: %v", tb.TotalDebit)
	}
	if tb.TotalCredit != 600 {
		t.Fatalf("unexpected total credit: %v", tb.TotalCredit)
	}
	if tb.TotalOpening != 1500 {
		t.Fatalf("unexpected total opening: %v", tb.TotalOpening)
	}
	if tb.TotalClosing != 1210 {
		t.Fatalf("unexpected closing total: %v", tb.TotalClosing)
	}
}

func TestBuildProfitAndLoss(t *testing.T) {
	accounts := []AccountBalance{
		{Code: "4000", Name: "Sales", Type: "REVENUE", Debit: 0, Credit: 1200},
		{Code: "5000", Name: "COGS", Type: "EXPENSE", Debit: 300, Credit: 0},
		{Code: "5100", Name: "Marketing", Type: "EXPENSE", Debit: 200, Credit: 0},
	}

	pl := BuildProfitAndLoss(accounts)
	if pl.Revenue.Total != 1200 {
		t.Fatalf("expected revenue total 1200 got %v", pl.Revenue.Total)
	}
	if pl.Expense.Total != 500 {
		t.Fatalf("expected expense total 500 got %v", pl.Expense.Total)
	}
	if pl.NetIncome != 700 {
		t.Fatalf("expected net income 700 got %v", pl.NetIncome)
	}
}

// Every section is positive in its usual direction, and the sides are equal because the
// earnings, of this year and earlier ones, belong to the owners.
func TestBuildBalanceSheet(t *testing.T) {
	accounts := []AccountBalance{
		{Code: "1000", Name: "Cash", Type: "ASSET", Opening: 600, Debit: 100, Credit: 20},
		{Code: "2000", Name: "AP", Type: "LIABILITY", Opening: 5, Debit: 10, Credit: 40},
		{Code: "3000", Name: "Equity", Type: "EQUITY", Opening: -500},
		{Code: "4000", Name: "Sales", Type: "REVENUE", Credit: 70},
		{Code: "5000", Name: "Rent", Type: "EXPENSE", Debit: 20},
		EarlierEarnings(-105),
	}
	bs := BuildBalanceSheet(accounts)
	if bs.Assets.Total != 680 || bs.Liabilities.Total != 25 || bs.Equity.Total != 655 || bs.TotalLiabilitiesAndEquity != 680 || bs.Difference != 0 {
		t.Fatalf("balance sheet = %#v", bs)
	}
	var equity []float64
	for _, row := range bs.Equity.Accounts {
		equity = append(equity, row.Balance)
	}
	if !slices.Equal(equity, []float64{500, 105, 50}) {
		t.Fatalf("equity = %#v", bs.Equity.Accounts)
	}
	accounts[0].Debit++
	if got := BuildBalanceSheet(accounts).Difference; got != 1 {
		t.Fatalf("difference = %v", got)
	}
	// Forty trillion in many accounts, each with cents.
	var large []AccountBalance
	for i := range 400 {
		amount := 100_000_000_000 + float64(i)/7
		large = append(large, AccountBalance{Code: "1", Type: "ASSET", Debit: amount})
		large = append(large, AccountBalance{Code: "2", Type: []string{"LIABILITY", "REVENUE"}[i%2], Opening: -amount / 3, Credit: amount - amount/3})
	}
	if sheet := BuildBalanceSheet(large); sheet.Difference != 0 {
		t.Fatalf("difference = %v of %v", sheet.Difference, sheet.Assets.Total)
	}
}

func TestYearStart(t *testing.T) {
	for _, tc := range []struct {
		day   string
		month int
		want  string
	}{
		{"2026-06-30", 1, "2026-01-01"}, {"2026-06-30", 7, "2025-07-01"}, {"2026-07-01", 7, "2026-07-01"}, {"2026-01-01", 1, "2026-01-01"}, {"2024-02-29", 12, "2023-12-01"},
	} {
		day, err := time.Parse(time.DateOnly, tc.day)
		if err != nil {
			t.Fatal(err)
		}
		if got := YearStart(day, tc.month).Format(time.DateOnly); got != tc.want {
			t.Errorf("YearStart(%s, %d) = %s", tc.day, tc.month, got)
		}
	}
}
