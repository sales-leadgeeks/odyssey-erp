package payroll

import (
	_ "embed"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The example is reproduced from the official PMK 168/2023 worked example;
// keeping it in testdata makes the release evidence reviewable without
// embedding a legal expectation in the calculator implementation.
//
//go:embed testdata/pph21_december_2024_tn_a.json
var pph21DecemberFixture []byte

type pph21AnnualFixture struct {
	Source                         string        `json:"source"`
	TaxYear                        int           `json:"tax_year"`
	EmployeeLabel                  string        `json:"employee_label"`
	PTKPAnnual                     Money         `json:"ptkp_annual"`
	JobExpenseRateBPS              int64         `json:"job_expense_rate_bps"`
	JobExpenseCap                  Money         `json:"job_expense_cap"`
	PensionContribution            Money         `json:"pension_contribution"`
	MandatoryReligiousContribution Money         `json:"mandatory_religious_contribution"`
	LastTaxPeriod                  int           `json:"last_tax_period"`
	Periods                        []PPh21Period `json:"periods"`
	Expected                       pph21Expected `json:"expected"`
}

type pph21Expected struct {
	GrossIncome                 Money `json:"gross_income"`
	JobExpense                  Money `json:"job_expense"`
	NetIncome                   Money `json:"net_income"`
	TaxableIncome               Money `json:"taxable_income"`
	AnnualPPh21                 Money `json:"annual_pph21"`
	WithheldBeforeLastTaxPeriod Money `json:"withheld_before_last_tax_period"`
	LastTaxPeriodPPh21          Money `json:"last_tax_period_pph21"`
}

func TestDecemberAnnualPPh21Reconciliation(t *testing.T) {
	var fixture pph21AnnualFixture
	if err := json.Unmarshal(pph21DecemberFixture, &fixture); err != nil {
		t.Fatalf("decode approved PPh 21 fixture: %v", err)
	}
	if fixture.Source == "" || fixture.TaxYear != 2024 || fixture.EmployeeLabel == "" {
		t.Fatalf("fixture is missing source identity: %+v", fixture)
	}

	upper := func(value Money) *Money { return &value }
	policy := PPh21AnnualPolicy{
		JobExpenseRateBPS:   fixture.JobExpenseRateBPS,
		JobExpenseCap:       fixture.JobExpenseCap,
		TaxableRoundingUnit: 1000,
		ProgressiveBrackets: []PPh21AnnualBracket{
			{UpperBound: upper(60000000), RateBPS: 500},
			{UpperBound: upper(250000000), RateBPS: 1500},
			{UpperBound: upper(500000000), RateBPS: 2500},
			{UpperBound: upper(5000000000), RateBPS: 3000},
			{RateBPS: 3500},
		},
	}
	got, err := CalculateAnnualPPh21(PPh21AnnualInput{
		PTKPAnnual:                     fixture.PTKPAnnual,
		Periods:                        fixture.Periods,
		PensionContribution:            fixture.PensionContribution,
		MandatoryReligiousContribution: fixture.MandatoryReligiousContribution,
		LastTaxPeriod:                  fixture.LastTaxPeriod,
	}, policy)
	if err != nil {
		t.Fatalf("annual PPh 21 calculation failed: %v", err)
	}

	if got.GrossIncome != fixture.Expected.GrossIncome || got.JobExpense != fixture.Expected.JobExpense || got.NetIncome != fixture.Expected.NetIncome || got.TaxableIncome != fixture.Expected.TaxableIncome || got.AnnualPPh21 != fixture.Expected.AnnualPPh21 || got.WithheldBeforeLastTaxPeriod != fixture.Expected.WithheldBeforeLastTaxPeriod || got.LastTaxPeriodPPh21 != fixture.Expected.LastTaxPeriodPPh21 {
		t.Fatalf("annual PPh 21 evidence mismatch: got=%+v expected=%+v", got, fixture.Expected)
	}
}

func TestAnnualPPh21AllowsRefundWhenPriorWithholdingIsHigher(t *testing.T) {
	upper := func(value Money) *Money { return &value }
	got, err := CalculateAnnualPPh21(PPh21AnnualInput{
		PTKPAnnual: 54000000,
		Periods:    []PPh21Period{{Month: 1, Gross: 5000000, Withheld: 1000}, {Month: 12, Gross: 5000000}},
	}, PPh21AnnualPolicy{
		JobExpenseRateBPS:   500,
		JobExpenseCap:       6000000,
		TaxableRoundingUnit: 1000,
		ProgressiveBrackets: []PPh21AnnualBracket{{UpperBound: upper(60000000), RateBPS: 500}, {RateBPS: 1500}},
	})
	if err != nil {
		t.Fatalf("annual PPh 21 calculation failed: %v", err)
	}
	if got.LastTaxPeriodPPh21 >= 0 {
		t.Fatalf("expected negative last-period correction, got %d", got.LastTaxPeriodPPh21)
	}
}

// TestSettleTheYear: the last tax period owes what the year owes less what was withheld, with the
// limit of the job expense for the months worked.
func TestSettleTheYear(t *testing.T) {
	upper := Money(60000000)
	basis := AnnualBasis{RuleID: 7, CapMonth: 500000, Month: 11, Months: 11, Pension: 3000000,
		Policy:  PPh21AnnualPolicy{JobExpenseRateBPS: 500, TaxableRoundingUnit: 1000, ProgressiveBrackets: []PPh21AnnualBracket{{UpperBound: &upper, RateBPS: 500}, {RateBPS: 1500}}},
		Earlier: []PPh21Period{{Month: 10, Gross: 10484000, Withheld: 262100}, {Gross: 94356000, Withheld: 2358900}}}
	tax, err := basis.settle(54000000, 10484000, 300000, 0)
	require.NoError(t, err)
	require.Equal(t, []Money{115324000, 5500000, 3300000, 52524000, 2626200, 5200}, []Money{tax.GrossIncome, tax.JobExpense, tax.PensionContribution, tax.TaxableIncome, tax.AnnualPPh21, tax.LastTaxPeriodPPh21})

	// A second payment in the last month counts what the first has withheld, or given back.
	basis.Earlier = append(basis.Earlier, PPh21Period{Month: 11, Gross: 10484000, Withheld: 5200})
	basis.Pension = 3300000
	tax, err = basis.settle(54000000, 1000000, 0, 0)
	require.NoError(t, err)
	require.Equal(t, []Money{116324000, 11, 50000}, []Money{tax.GrossIncome, Money(tax.Months), tax.LastTaxPeriodPPh21}, "5% of another million")

	basis.Problem = &MonthsError{Missing: 2}
	_, err = basis.settle(54000000, 1000000, 0, 0)
	require.ErrorIs(t, err, basis.Problem)
}

// TestTaxThatComesBackIsADebit: a department can get more tax back than it owes.
func TestTaxThatComesBackIsADebit(t *testing.T) {
	posting := Posting{Accounts: AccountMappings{1, 2, 3, 4, 5}, Groups: []PostingGroup{{EmployerBPJS: 500, EmployeeBPJS: 300, Tax: -250, Net: 9950}, {Tax: -127742, Net: 127700}}}
	entry := journalOf(posting, 1)
	var debit, credit float64
	for _, line := range entry.Lines {
		require.GreaterOrEqual(t, line.Debit, 0.0)
		require.GreaterOrEqual(t, line.Credit, 0.0)
		debit, credit = debit+line.Debit, credit+line.Credit
	}
	require.InDelta(t, debit, credit, 0)
	require.InDelta(t, float64(posting.total()), credit, 0)
}
