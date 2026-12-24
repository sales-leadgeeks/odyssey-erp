package reports

import (
	"math"
	"sort"
	"strings"
)

// BalanceSheetAccount summarises an account for assets, liabilities, or equity.
// Code is empty for what the report works out itself.
type BalanceSheetAccount struct {
	Code    string
	Name    string
	Balance float64
}

// BalanceSheetSection contains the accounts and totals for a classification.
type BalanceSheetSection struct {
	Label    string
	Accounts []BalanceSheetAccount
	Total    float64
}

// BalanceSheet is the structured response for the balance sheet report. Every section
// is positive in its usual direction, so assets equal liabilities and equity.
type BalanceSheet struct {
	Assets                    BalanceSheetSection
	Liabilities               BalanceSheetSection
	Equity                    BalanceSheetSection
	TotalLiabilitiesAndEquity float64
	Difference                float64 // of the two sides, zero unless the ledger is out of balance
}

// Sections lists the sections in the order of the report.
func (b BalanceSheet) Sections() []BalanceSheetSection {
	return []BalanceSheetSection{b.Assets, b.Liabilities, b.Equity}
}

// BuildBalanceSheet aggregates balances into assets, liabilities, and equity sections.
// Revenue less expenses belongs to the owners before any closing journal is posted, so
// it is part of the equity.
func BuildBalanceSheet(accounts []AccountBalance) BalanceSheet {
	assets := BalanceSheetSection{Label: "Aset / Assets"}
	liabilities := BalanceSheetSection{Label: "Liabilitas / Liabilities"}
	equity := BalanceSheetSection{Label: "Ekuitas / Equity"}
	var earned float64
	var worked []BalanceSheetAccount // without an account

	add := func(section *BalanceSheetSection, acc AccountBalance, balance float64) {
		row := BalanceSheetAccount{Code: acc.Code, Name: acc.Name, Balance: balance}
		section.Total += balance
		if acc.Code == "" {
			worked = append(worked, row)
			return
		}
		section.Accounts = append(section.Accounts, row)
	}
	for _, acc := range accounts {
		switch strings.ToUpper(acc.Type) {
		case "ASSET":
			add(&assets, acc, acc.Closing())
		case "LIABILITY":
			add(&liabilities, acc, credit(acc))
		case "EQUITY":
			add(&equity, acc, credit(acc))
		default:
			earned += credit(acc)
		}
	}
	for _, section := range []*BalanceSheetSection{&assets, &liabilities, &equity} {
		sort.Slice(section.Accounts, func(i, j int) bool { return section.Accounts[i].Code < section.Accounts[j].Code })
	}
	equity.Accounts = append(equity.Accounts, worked...)
	equity.Accounts = append(equity.Accounts, BalanceSheetAccount{Name: "Laba tahun berjalan / Earnings of this year", Balance: earned})
	equity.Total += earned

	total := liabilities.Total + equity.Total
	difference := assets.Total - total
	// Adding up large amounts is off by a few units in the last of about 16 digits.
	if math.Abs(difference) < max(0.005, math.Abs(total)*1e-13) {
		difference = 0
	}
	return BalanceSheet{Assets: assets, Liabilities: liabilities, Equity: equity, TotalLiabilitiesAndEquity: total, Difference: difference}
}

// credit is the closing balance of an account that usually has a credit. A zero has no
// sign.
func credit(acc AccountBalance) float64 {
	if closing := acc.Closing(); closing != 0 {
		return -closing
	}
	return 0
}
