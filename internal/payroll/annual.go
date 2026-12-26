package payroll

import (
	"errors"
	"fmt"
)

var (
	ErrInvalidAnnualInput  = errors.New("payroll: invalid annual PPh 21 input")
	ErrInvalidAnnualPolicy = errors.New("payroll: invalid annual PPh 21 policy")
	// ErrNoAnnualRules refuses a run with somebody's last tax period.
	ErrNoAnnualRules = errors.New("payroll: no reviewed rules for the tax of the year")
	// ErrMonthsTwice refuses opening figures for more months than were not paid with Odyssey.
	ErrMonthsTwice = errors.New("payroll: opening figures repeat months of the tax year")
)

// PPh21Period is the gross income and withholding recorded for one tax
// period. Month is the calendar month number, 1 through 12. For the last tax period Withheld is
// what an earlier payment of the same month withheld.
type PPh21Period struct {
	Month    int
	Gross    Money
	Withheld Money // negative after a refund
}

// PPh21AnnualInput contains the evidence needed to calculate the last-tax-
// period PPh 21 amount for a permanent employee. The periods are deliberately
// supplied by the caller so a payroll run can retain the exact monthly values
// used for the annual certificate.
type PPh21AnnualInput struct {
	PTKPAnnual                     Money
	Periods                        []PPh21Period
	PensionContribution            Money
	MandatoryReligiousContribution Money
	// Former is what the certificate of a former employer says of the same year.
	Former        FormerIncome
	LastTaxPeriod int
}

// FormerIncome is the net income that somebody had from a former employer, and the tax withheld from it.
type FormerIncome struct{ Net, Withheld Money }

// PPh21AnnualBracket is one progressive annual PPh 21 band. A nil UpperBound
// marks the final, unlimited band. Bounds are inclusive from the tax
// authority's perspective; the implementation applies each rate to the
// amount above the previous bound.
type PPh21AnnualBracket struct {
	UpperBound *Money
	RateBPS    int64
}

// PPh21AnnualPolicy keeps volatile annual-tax rules explicit and versionable.
// It is intentionally passed to CalculateAnnualPPh21 instead of being hidden
// in the calculator, so a new reviewed rule version can be selected without
// changing historical payroll results.
type PPh21AnnualPolicy struct {
	JobExpenseRateBPS   int64
	JobExpenseCap       Money
	TaxableRoundingUnit Money
	ProgressiveBrackets []PPh21AnnualBracket
}

// PPh21AnnualResult is the auditable annual calculation and the amount due in
// the last tax period. LastTaxPeriodPPh21 may be negative when prior monthly
// withholding exceeded the annual liability and must not be clamped.
type PPh21AnnualResult struct {
	GrossIncome                    Money
	JobExpense                     Money
	PensionContribution            Money
	MandatoryReligiousContribution Money
	NetIncome                      Money
	PTKPAnnual                     Money
	TaxableIncome                  Money
	AnnualPPh21                    Money
	WithheldBeforeLastTaxPeriod    Money
	LastTaxPeriodPPh21             Money
	Former                         FormerIncome // part of NetIncome and of what was withheld before
}

// MonthsError refuses to settle a year of which figures are missing.
type MonthsError struct{ Missing int }

func (e *MonthsError) Error() string {
	return fmt.Sprintf("payroll: figures of %d months of the tax year are missing", e.Missing)
}

// RunError refuses to settle a year around a payroll that would be left out of it.
type RunError struct {
	Period string
	Later  bool // and submitted already
}

func (e *RunError) Error() string {
	if e.Later {
		return "payroll: the later period " + e.Period + " was submitted already"
	}
	return "payroll: the earlier period " + e.Period + " is not posted"
}

// AnnualBasis is what the tax year of somebody had before their last tax period.
type AnnualBasis struct {
	RuleID   int64
	Policy   PPh21AnnualPolicy // without the limit of the job expense, which depends on the months
	CapMonth Money
	Month    int
	Months   int           // with income, the last one included
	Earlier  []PPh21Period // month 0 for opening figures
	Pension  Money
	// Religious is what was deducted for zakat before.
	Religious Money
	Former    FormerIncome
	Problem   error // why the year cannot be settled
}

// AnnualTax is how the tax of the last tax period came about.
type AnnualTax struct {
	RuleID int64
	Months int
	PPh21AnnualResult
}

// settle calculates the tax of the last tax period from the income of the year.
func (b AnnualBasis) settle(ptkp, gross, pension, religious Money) (*AnnualTax, error) {
	if b.Problem != nil {
		return nil, b.Problem
	}
	months := min(b.Months, b.Month) // opening figures may repeat a month
	byMonth := map[int]*PPh21Period{b.Month: {Month: b.Month, Gross: gross}}
	for _, earlier := range b.Earlier {
		month := max(earlier.Month, 1)
		if byMonth[month] == nil {
			byMonth[month] = &PPh21Period{Month: month}
		}
		byMonth[month].Gross += earlier.Gross
		byMonth[month].Withheld += earlier.Withheld
	}
	in := PPh21AnnualInput{PTKPAnnual: ptkp, PensionContribution: b.Pension + pension, MandatoryReligiousContribution: b.Religious + religious, Former: b.Former, LastTaxPeriod: b.Month}
	for _, period := range byMonth {
		in.Periods = append(in.Periods, *period)
	}
	policy := b.Policy
	policy.JobExpenseCap = b.CapMonth * Money(months)
	result, err := CalculateAnnualPPh21(in, policy)
	return &AnnualTax{RuleID: b.RuleID, Months: months, PPh21AnnualResult: result}, err
}

// CalculateAnnualPPh21 applies the last-tax-period rule: annual tax under the
// progressive rates minus PPh 21 already withheld in earlier periods. It is
// suitable for December or an earlier termination month when the caller sets
// LastTaxPeriod to that month and supplies the corresponding period history.
func CalculateAnnualPPh21(in PPh21AnnualInput, policy PPh21AnnualPolicy) (PPh21AnnualResult, error) {
	if in.PTKPAnnual < 0 || in.PensionContribution < 0 || in.MandatoryReligiousContribution < 0 || in.Former.Net < 0 || in.Former.Withheld < 0 || len(in.Periods) == 0 {
		return PPh21AnnualResult{}, ErrInvalidAnnualInput
	}
	if in.LastTaxPeriod == 0 {
		in.LastTaxPeriod = 12
	}
	if in.LastTaxPeriod < 1 || in.LastTaxPeriod > 12 {
		return PPh21AnnualResult{}, ErrInvalidAnnualInput
	}
	if policy.JobExpenseRateBPS < 0 || policy.JobExpenseCap < 0 || policy.TaxableRoundingUnit <= 0 || !validAnnualBrackets(policy.ProgressiveBrackets) {
		return PPh21AnnualResult{}, ErrInvalidAnnualPolicy
	}

	var result PPh21AnnualResult
	seenMonths := make(map[int]struct{}, len(in.Periods))
	for _, period := range in.Periods {
		if period.Month < 1 || period.Month > 12 || period.Gross < 0 {
			return PPh21AnnualResult{}, ErrInvalidAnnualInput
		}
		if _, exists := seenMonths[period.Month]; exists {
			return PPh21AnnualResult{}, ErrInvalidAnnualInput
		}
		seenMonths[period.Month] = struct{}{}
		result.GrossIncome += period.Gross
		result.WithheldBeforeLastTaxPeriod += period.Withheld
	}
	if _, exists := seenMonths[in.LastTaxPeriod]; !exists {
		return PPh21AnnualResult{}, ErrInvalidAnnualInput
	}

	result.JobExpense = Percent(result.GrossIncome, policy.JobExpenseRateBPS)
	if policy.JobExpenseCap > 0 && result.JobExpense > policy.JobExpenseCap {
		result.JobExpense = policy.JobExpenseCap
	}
	result.PensionContribution = in.PensionContribution
	result.MandatoryReligiousContribution = in.MandatoryReligiousContribution
	result.NetIncome = result.GrossIncome - result.JobExpense - result.PensionContribution - result.MandatoryReligiousContribution
	if result.NetIncome < 0 {
		result.NetIncome = 0
	}
	result.Former = in.Former
	result.NetIncome += in.Former.Net
	result.WithheldBeforeLastTaxPeriod += in.Former.Withheld
	result.PTKPAnnual = in.PTKPAnnual
	result.TaxableIncome = result.NetIncome - result.PTKPAnnual
	if result.TaxableIncome < 0 {
		result.TaxableIncome = 0
	}
	// PMK 168/2023 requires the annual taxable income used for the progressive
	// rates to be rounded down to a full thousand rupiah.
	result.TaxableIncome = (result.TaxableIncome / policy.TaxableRoundingUnit) * policy.TaxableRoundingUnit
	result.AnnualPPh21 = progressivePPh21(result.TaxableIncome, policy.ProgressiveBrackets)
	result.LastTaxPeriodPPh21 = result.AnnualPPh21 - result.WithheldBeforeLastTaxPeriod
	return result, nil
}

func validAnnualBrackets(brackets []PPh21AnnualBracket) bool {
	if len(brackets) == 0 {
		return false
	}
	var previous Money
	for i, bracket := range brackets {
		if bracket.RateBPS < 0 {
			return false
		}
		if bracket.UpperBound == nil {
			return i == len(brackets)-1
		}
		if *bracket.UpperBound <= previous {
			return false
		}
		previous = *bracket.UpperBound
	}
	return false
}

func progressivePPh21(taxable Money, brackets []PPh21AnnualBracket) Money {
	if taxable <= 0 {
		return 0
	}
	var tax Money
	var lower Money
	remaining := taxable
	for _, bracket := range brackets {
		band := remaining
		if bracket.UpperBound != nil {
			upper := *bracket.UpperBound
			if taxable <= lower {
				break
			}
			band = taxable - lower
			if band > upper-lower {
				band = upper - lower
			}
		}
		if band > 0 {
			tax += Percent(band, bracket.RateBPS)
			remaining -= band
		}
		if bracket.UpperBound == nil || remaining <= 0 {
			break
		}
		lower = *bracket.UpperBound
	}
	return tax
}
