package reports

import "time"

// BalanceScope limits the account balance queries to one company's view of
// the shared ledger and, optionally, to entries dated on or before AsOf.
// A zero AsOf means no date bound. CompanyID must be positive.
//
// With a From, what was posted before that day is the opening balance. YearStart
// is then the first day of its fiscal year: revenue and expenses start at zero
// there, and what they came to before is a balance of its own (EarlierEarnings).
type BalanceScope struct {
	CompanyID int64
	AsOf      time.Time
	From      time.Time
	YearStart time.Time
	// CashOnly leaves out entries between the equity and the result, such as a closing
	// journal: they move no cash, and would show the earnings of a year as money of its
	// owners.
	CashOnly bool
}

// YearStart returns the first day of the fiscal year of day, for years that
// start in the given month.
func YearStart(day time.Time, month int) time.Time {
	year := day.Year()
	if int(day.Month()) < month {
		year--
	}
	return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
}

// DimensionFilter limits reports to posted lines carrying a reporting dimension.
type DimensionFilter struct {
	DepartmentID int64
	CostCenterID int64
}

// TrialBalanceViewModel holds SSR/PDF data for the trial balance report.
type TrialBalanceViewModel struct {
	CompanyName   string
	PeriodLabel   string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	From          string // the first day that is not in the opening balance
	Currency      string
	Report        TrialBalance
}

// ProfitAndLossViewModel holds SSR/PDF data for profit & loss.
type ProfitAndLossViewModel struct {
	CompanyName   string
	PeriodLabel   string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	Report        ProfitAndLoss
}

// BalanceSheetViewModel contains data for the balance sheet report.
type BalanceSheetViewModel struct {
	CompanyName   string
	PeriodLabel   string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	Currency      string
	Report        BalanceSheet
}

// CashFlowViewModel contains data for the cash flow report.
type CashFlowViewModel struct {
	CompanyName   string
	PeriodLabel   string
	From          string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	Currency      string
	Report        CashFlow
}

// Sections lists the activities in the order of the statement.
func (m CashFlowViewModel) Sections() []CashFlowSection {
	return []CashFlowSection{m.Report.Operating, m.Report.Investing, m.Report.Financing}
}

// BudgetVsActualViewModel contains data for the budget comparison report.
type BudgetVsActualViewModel struct {
	CompanyName   string
	PeriodLabel   string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	Report        BudgetVsActual
}
