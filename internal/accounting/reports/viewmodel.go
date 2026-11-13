package reports

import "time"

// BalanceScope limits the account balance queries to one company's view of
// the shared ledger and, optionally, to entries dated on or before AsOf.
// A zero AsOf means no date bound. CompanyID must be positive.
type BalanceScope struct {
	CompanyID int64
	AsOf      time.Time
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
	Report        BalanceSheet
}

// CashFlowViewModel contains data for the cash flow report.
type CashFlowViewModel struct {
	CompanyName   string
	PeriodLabel   string
	BranchName    string
	FilterPeriod  string
	FilterBranch  string
	FilterCompany string
	Report        CashFlow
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
