package payroll

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func money(v Money) *Money { return &v }

func testRules() Rules {
	return Rules{TaxVersionID: 1, BPJSVersionID: 2, PTKPCategory: map[string]string{"TK/0": "A", "TK/1": "A", "K/0": "A", "TK/2": "B", "TK/3": "B", "K/1": "B", "K/2": "B", "K/3": "C"}, PTKPAnnual: map[string]Money{"TK/0": 54000000, "TK/1": 58500000, "K/0": 58500000, "TK/2": 63000000, "TK/3": 67500000, "K/1": 63000000, "K/2": 67500000, "K/3": 72000000}, TER: []TERBracket{
		{Category: "A", LowerBound: 0, UpperBound: money(5400000), RateBPS: 0}, {Category: "A", LowerBound: 5400000, UpperBound: money(5650000), RateBPS: 25},
		{Category: "B", LowerBound: 0, UpperBound: money(6200000), RateBPS: 0}, {Category: "B", LowerBound: 6200000, UpperBound: money(6500000), RateBPS: 25},
		{Category: "C", LowerBound: 0, UpperBound: money(6600000), RateBPS: 0}, {Category: "C", LowerBound: 6600000, UpperBound: money(6950000), RateBPS: 25},
		{Category: "A", LowerBound: 13750000, UpperBound: money(15100000), RateBPS: 600}, {Category: "A", LowerBound: 15100000, UpperBound: money(16950000), RateBPS: 700},
	}, BPJS: []BPJSRule{{Program: "HEALTH", EmployeeRateBPS: 100, EmployerRateBPS: 400, WageCap: 12000000, EmployerTaxable: true}, {Program: "JP", EmployeeRateBPS: 100, EmployerRateBPS: 200, WageCap: 11086300}, {Program: "JHT", EmployeeRateBPS: 200, EmployerRateBPS: 370}, {Program: "JKK", EmployerRateBPS: 54, EmployerTaxable: true}, {Program: "JKM", EmployerRateBPS: 30, EmployerTaxable: true}}}
}

func testPolicy() Policy {
	return Policy{VersionID: 3, OvertimeDivisor: 173, FirstHourMultiplierBPS: 15000, SubsequentHourMultiplierBPS: 20000, RoundingUnit: 1}
}

func TestTERPTKPCategoriesAndBoundary(t *testing.T) {
	expected := map[string]string{"TK/0": "A", "TK/1": "A", "K/0": "A", "TK/2": "B", "TK/3": "B", "K/1": "B", "K/2": "B", "K/3": "C"}
	for status, category := range expected {
		require.Equal(t, category, testRules().PTKPCategory[status], status)
	}
	for _, tc := range []struct {
		code, category string
		gross          Money
	}{{"TK/0", "A", 5500000}, {"TK/2", "B", 6300000}, {"K/3", "C", 6700000}} {
		t.Run(tc.category, func(t *testing.T) {
			rate, ok := FindTERRate(tc.category, tc.gross, testRules().TER)
			require.True(t, ok)
			require.Equal(t, int64(25), rate)
		})
	}
	rate, ok := FindTERRate("A", 5400000, testRules().TER)
	require.True(t, ok)
	require.Zero(t, rate)
}

func TestBPJSCapsAndCompleteBreakdown(t *testing.T) {
	result, err := Calculate(Input{EmployeeID: 7, PTKPCode: "TK/0", BaseSalary: 15000000, BPJSWage: 15000000, BPJSHealth: true, BPJSEmployment: true}, testRules(), testPolicy())
	require.NoError(t, err)
	var health, pension Contribution
	for _, c := range result.Contributions {
		if c.Program == "HEALTH" {
			health = c
		}
		if c.Program == "JP" {
			pension = c
		}
	}
	require.Equal(t, Money(12000000), health.WageBase)
	require.Equal(t, Money(11086300), pension.WageBase)
	require.Equal(t, Money(110863), pension.Employee)
	require.Positive(t, result.EmployerBPJS)
}

func TestOvertimeTHRNegativeAdjustmentAndRounding(t *testing.T) {
	policy := testPolicy()
	require.Equal(t, Money(202312), OvertimePay(10000000, 120, false, policy))
	require.Equal(t, Money(5000000), THRAmount(10000000, 6))
	require.Equal(t, Money(10000000), THRAmount(10000000, 12))
	result, err := Calculate(Input{EmployeeID: 1, PTKPCode: "TK/0", BaseSalary: 5000000, Adjustments: -500000, BPJSWage: 0}, testRules(), policy)
	require.NoError(t, err)
	require.Equal(t, Money(4500000), result.Gross)
	require.Equal(t, Money(4500000), result.NetPay)
	require.Equal(t, Money(54000000), result.PTKPAnnual)
	require.Equal(t, Money(1300), Round(1250, 100))
	require.Equal(t, Money(-1300), Round(-1250, 100))
}

// TestWhatPaysAndWhatIsTaxed: every day has a first hour of overtime, a component that is not taxable
// is paid but not taxed, and nobody owes money for having worked.
func TestWhatPaysAndWhatIsTaxed(t *testing.T) {
	in := Input{EmployeeID: 1, PTKPCode: "TK/0", BaseSalary: 5000000, OvertimeDays: []int64{60, 60, 90}}
	result, err := Calculate(in, testRules(), testPolicy())
	require.NoError(t, err)
	// 5,000,000 / 173 = 28,901.73 an hour: three first hours at 1.5 and a half at 2.
	require.Equal(t, Money(158960), result.Overtime)
	require.Equal(t, result.Gross, result.TaxableGross)
	in.BPJSWage = 6000000 // with fixed allowances
	policy := testPolicy()
	policy.OvertimeWithAllowances = true
	result, err = Calculate(in, testRules(), policy)
	require.NoError(t, err)
	require.Equal(t, Money(190751), result.Overtime)
	in.BPJSWage = 0

	in.OvertimeDays, in.Allowances, in.NotTaxable = nil, 500000, 500000
	result, err = Calculate(in, testRules(), testPolicy())
	require.NoError(t, err)
	require.Equal(t, []Money{5500000, 5000000, 0}, []Money{result.Gross, result.TaxableGross, result.PPh21}, "taxed, it would cost 0.25%")

	in.OtherDeductions = 20000000
	_, err = Calculate(in, testRules(), testPolicy())
	require.ErrorIs(t, err, ErrNothingLeft)
	require.Contains(t, PeopleError{{"Ayu", err}}.Error(), "Cannot be calculated: Ayu (the deductions exceed the pay after tax)")
}

// TestARoundedNetPayBalances: the journal costs what is paid out and withheld.
func TestARoundedNetPayBalances(t *testing.T) {
	policy := testPolicy()
	policy.RoundingUnit = 100
	result, err := Calculate(Input{EmployeeID: 1, PTKPCode: "TK/0", BaseSalary: 14000000, BPJSWage: 14000033, BPJSHealth: true, BPJSEmployment: true}, testRules(), policy)
	require.NoError(t, err)
	require.NotEqual(t, result.Gross, result.NetPay+result.EmployeeBPJS+result.PPh21, "the case is one that rounds")
	entry := journalOf(Posting{Accounts: AccountMappings{1, 2, 3, 4, 5}, Groups: []PostingGroup{{EmployerBPJS: result.EmployerBPJS, EmployeeBPJS: result.EmployeeBPJS, Tax: result.PPh21, Net: result.NetPay,
		OtherDeductions: 300, Withheld: []Withheld{{AccountID: 6, Amount: 300}}}}}, 1)
	var debit, credit float64
	for _, line := range entry.Lines {
		debit, credit = debit+line.Debit, credit+line.Credit
		if line.AccountID == 3 {
			require.InDelta(t, float64(result.NetPay), line.Credit, 0, "what the bank pays")
		}
	}
	require.InDelta(t, debit, credit, 0)
	require.InDelta(t, 300, entry.Lines[len(entry.Lines)-1].Credit, 0)
}

func TestOfficialDJPExampleMonthlyTER(t *testing.T) {
	// PP 58/2023 explanation: K/0, Rp10m monthly gross uses TER A at 2%.
	rate, ok := FindTERRate("A", 10000000, append(testRules().TER, TERBracket{Category: "A", LowerBound: 9650000, UpperBound: money(10050000), RateBPS: 200}))
	require.True(t, ok)
	require.Equal(t, int64(200), rate)
	require.Equal(t, Money(200000), Percent(10000000, rate))
}

func TestIndonesiaPayrollCalculationTables(t *testing.T) {
	tests := []struct {
		name     string
		code     string
		category string
		gross    Money
		wantRate int64
		wantPTKP Money
	}{
		{"TK/0 TER A zero", "TK/0", "A", 5400000, 0, 54000000},
		{"TK/1 TER A", "TK/1", "A", 5500000, 25, 58500000},
		{"TK/2 TER B", "TK/2", "B", 6300000, 25, 63000000},
		{"K/3 TER C", "K/3", "C", 6700000, 25, 72000000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rate, ok := FindTERRate(tc.category, tc.gross, testRules().TER)
			require.True(t, ok)
			require.Equal(t, tc.wantRate, rate)
			require.Equal(t, tc.wantPTKP, testRules().PTKPAnnual[tc.code])
		})
	}
}

func TestBPJSContributionCapsAndFloorsTable(t *testing.T) {
	tests := []struct {
		program                              string
		wantBase, wantEmployee, wantEmployer Money
	}{
		{"HEALTH", 12000000, 120000, 480000},
		{"JP", 11086300, 110863, 221726},
		{"JHT", 15000000, 300000, 555000},
		{"JKK", 15000000, 0, 81000},
		{"JKM", 15000000, 0, 45000},
	}
	result, err := Calculate(Input{EmployeeID: 7, PTKPCode: "TK/0", BaseSalary: 15000000, BPJSWage: 15000000, BPJSHealth: true, BPJSEmployment: true}, testRules(), testPolicy())
	require.NoError(t, err)
	byProgram := make(map[string]Contribution, len(result.Contributions))
	for _, contribution := range result.Contributions {
		byProgram[contribution.Program] = contribution
	}
	for _, tc := range tests {
		t.Run(tc.program, func(t *testing.T) {
			got := byProgram[tc.program]
			require.Equal(t, tc.wantBase, got.WageBase)
			require.Equal(t, tc.wantEmployee, got.Employee)
			require.Equal(t, tc.wantEmployer, got.Employer)
		})
	}
}

func TestOvertimeTHRAdjustmentAndRoundingTables(t *testing.T) {
	policy := testPolicy()
	for _, tc := range []struct {
		name string
		base Money
		mins int64
		want Money
	}{
		{"no overtime", 10000000, 0, 0},
		{"first hour", 10000000, 60, 86705},
		{"two hours", 10000000, 120, 202312},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, OvertimePay(tc.base, tc.mins, false, policy)) })
	}
	for _, tc := range []struct {
		months int64
		want   Money
	}{
		{0, 0}, {1, 833333}, {6, 5000000}, {12, 10000000}, {18, 10000000},
	} {
		require.Equal(t, tc.want, THRAmount(10000000, tc.months))
	}
	for _, tc := range []struct {
		value, unit, want Money
	}{
		{1250, 100, 1300}, {-1250, 100, -1300}, {1499, 100, 1500},
	} {
		require.Equal(t, tc.want, Round(tc.value, tc.unit))
	}
	result, err := Calculate(Input{EmployeeID: 1, PTKPCode: "TK/0", BaseSalary: 5000000, Adjustments: -500000, OtherDeductions: 100000, BPJSWage: 0}, testRules(), policy)
	require.NoError(t, err)
	require.Equal(t, Money(4500000), result.Gross)
	require.Equal(t, Money(4400000), result.NetPay)
}

func TestLeaveDaysExactSurvivesIntoBreakdown(t *testing.T) {
	rounded, exact, err := normalizeLeaveDays("1.5")
	require.NoError(t, err)
	require.Equal(t, int64(2), rounded)
	require.Equal(t, "1.5", exact)
	result, err := Calculate(Input{EmployeeID: 1, PTKPCode: "TK/0", BaseSalary: 5000000, LeaveDays: rounded, LeaveDaysExact: exact}, testRules(), testPolicy())
	require.NoError(t, err)
	require.Equal(t, int64(2), result.LeaveDays)
	require.Equal(t, "1.5", result.LeaveDaysExact)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var breakdown map[string]any
	require.NoError(t, json.Unmarshal(raw, &breakdown))
	require.Equal(t, "1.5", breakdown["LeaveDaysExact"])
	require.EqualValues(t, 2, breakdown["LeaveDays"])
}

func TestNormalizeLeaveDays(t *testing.T) {
	for raw, want := range map[string]struct {
		days  int64
		exact string
	}{"0": {0, "0"}, "2.0": {2, "2"}, "0.5": {1, "0.5"}, "3": {3, "3"}} {
		days, exact, err := normalizeLeaveDays(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want.days, days, raw)
		require.Equal(t, want.exact, exact, raw)
	}
	_, _, err := normalizeLeaveDays("abc")
	require.Error(t, err)
}

// TestOvertimeOnRestDays: 1,730,000 a month is 10,000 an hour. Eight hours are paid twice, the ninth three times, and
// later ones four times.
func TestOvertimeOnRestDays(t *testing.T) {
	policy := Policy{VersionID: 1, OvertimeDivisor: 173, FirstHourMultiplierBPS: 15000, SubsequentHourMultiplierBPS: 20000, RoundingUnit: 1, RestHours: 8, RestFirstBPS: 20000, RestNextBPS: 30000, RestLaterBPS: 40000}
	for hours, want := range map[int64]Money{1: 20000, 8: 160000, 9: 190000, 11: 270000} {
		require.Equal(t, want, OvertimePay(1730000, hours*60, true, policy), hours)
	}
	require.Equal(t, Money(35000), OvertimePay(1730000, 120, false, policy))
	require.Equal(t, Money(35000+190000), overtimePay(1730000, []int64{120}, []int64{540}, policy))
	policy.RestHours = 0
	require.Equal(t, Money(35000), OvertimePay(1730000, 120, true, policy), "like a working day without rates of its own")
}

// TestAFormerEmployerAndZakat: what the certificate says joins the year, and zakat leaves it.
func TestAFormerEmployerAndZakat(t *testing.T) {
	upper := Money(60000000)
	in := PPh21AnnualInput{PTKPAnnual: 54000000, LastTaxPeriod: 12, Periods: []PPh21Period{{Month: 11, Gross: 40000000, Withheld: 1000000}, {Month: 12, Gross: 40000000}}, MandatoryReligiousContribution: 2000000, Former: FormerIncome{Net: 30000000, Withheld: 700000}}
	policy := PPh21AnnualPolicy{JobExpenseRateBPS: 500, JobExpenseCap: 1000000, TaxableRoundingUnit: 1000, ProgressiveBrackets: []PPh21AnnualBracket{{UpperBound: &upper, RateBPS: 500}, {RateBPS: 1500}}}
	tax, err := CalculateAnnualPPh21(in, policy)
	require.NoError(t, err)
	// 80 - 1 job expense - 2 zakat + 30 from before - 54 = 53 million at 5%, less what both have withheld.
	require.Equal(t, []Money{107000000, 53000000, 2650000, 1700000, 950000}, []Money{tax.NetIncome, tax.TaxableIncome, tax.AnnualPPh21, tax.WithheldBeforeLastTaxPeriod, tax.LastTaxPeriodPPh21})
}
