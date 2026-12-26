package payroll

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
)

var (
	ErrInvalidInput = errors.New("payroll: invalid calculation input")
	ErrMissingRule  = errors.New("payroll: required rule is missing")
	// ErrNothingLeft refuses to deduct more than somebody earns.
	ErrNothingLeft = errors.New("payroll: deductions exceed the pay")
	// ErrNotPaid refuses a run with something for somebody whom it does not pay.
	ErrNotPaid = errors.New("payroll: somebody has a one-off but is not paid")
)

// Money is an integer number of rupiah. Payroll never uses binary floating point.
type Money int64

type TERBracket struct {
	Category   string
	LowerBound Money
	UpperBound *Money
	RateBPS    int64
}

type BPJSRule struct {
	Program         string
	EmployeeRateBPS int64
	EmployerRateBPS int64
	WageFloor       Money
	WageCap         Money
	EmployerTaxable bool
}

type Rules struct {
	TaxVersionID, BPJSVersionID int64
	PTKPCategory                map[string]string
	PTKPAnnual                  map[string]Money
	TER                         []TERBracket
	BPJS                        []BPJSRule
}

type Policy struct {
	VersionID                   int64
	OvertimeDivisor             int64
	FirstHourMultiplierBPS      int64
	SubsequentHourMultiplierBPS int64
	RoundingUnit                Money
	// OvertimeWithAllowances pays overtime on the wage for BPJS: base salary and fixed allowances.
	OvertimeWithAllowances bool
	// RestHours are the first hours of overtime on a rest day or holiday, which have the first of three rates; the hour
	// after them has the next, and those that follow the later one. Without it such days are paid like the others.
	RestHours                               int64
	RestFirstBPS, RestNextBPS, RestLaterBPS int64
}

type Input struct {
	EmployeeID                   int64
	PTKPCode                     string
	BaseSalary, Allowances, THR  Money
	Adjustments, OtherDeductions Money
	// NotTaxable is the part of allowances and adjustments that is not taxed.
	NotTaxable Money
	BPJSWage   Money
	// OvertimeDays are the minutes of overtime of each day: every day has a first hour.
	OvertimeDays []int64
	// RestDays are the same for rest days and holidays.
	RestDays []int64
	// Religious is the part of OtherDeductions that reduces the income of the year, such as zakat.
	Religious Money
	// Items are what allowances, adjustments and deductions consist of.
	Items                     []Item
	AttendanceDays, LeaveDays int64
	// LeaveDaysExact is the unrounded approved leave total (e.g. "1.5"); informational only.
	LeaveDaysExact             string
	BPJSHealth, BPJSEmployment bool
	// Month is what earlier payrolls of the same month had: the monthly rate is for all of it.
	Month MonthSoFar
	// Annual is set in the last tax period of the employee.
	Annual *AnnualBasis
}

// MonthSoFar is the taxable income of a month and the tax withheld from it.
type MonthSoFar struct{ Gross, Withheld Money }

// Item is an addition to somebody's pay or a deduction from it.
type Item struct {
	ComponentID      int64
	Code, Name, Kind string
	OneOff           bool
	Religious        bool `json:",omitempty"` // it reduces the income of the year
	Amount           Money
}

type Contribution struct {
	Program            string
	WageBase           Money
	Employee, Employer Money
	EmployerTaxable    bool
}

type Result struct {
	EmployeeID                            int64
	TaxVersionID, BPJSVersionID, PolicyID int64
	PTKPCode, TERCategory                 string
	PTKPAnnual                            Money
	BaseSalary, Allowances, Overtime, THR Money
	Adjustments, Gross, TaxableGross      Money
	EmployeeBPJS, EmployerBPJS, PPh21     Money
	OtherDeductions, NetPay               Money
	TERRateBPS                            int64
	Contributions                         []Contribution
	Items                                 []Item
	// Annual is how PPh21 came about in the last tax period; TERRateBPS is 0 then.
	Annual *AnnualTax `json:",omitempty"`
	// Short is tax that could not be withheld, because it is more than the pay.
	Short                     Money `json:",omitempty"`
	AttendanceDays, LeaveDays int64
	LeaveDaysExact            string
}

func Calculate(in Input, rules Rules, policy Policy) (Result, error) {
	category := rules.PTKPCategory[in.PTKPCode]
	if in.EmployeeID <= 0 || in.BaseSalary < 0 || in.Allowances < 0 || in.THR < 0 || in.OtherDeductions < 0 || in.BPJSWage < 0 || policy.OvertimeDivisor <= 0 || policy.RoundingUnit <= 0 {
		return Result{}, ErrInvalidInput
	}
	ptkpAnnual := rules.PTKPAnnual[in.PTKPCode]
	if category == "" || ptkpAnnual <= 0 || rules.TaxVersionID <= 0 || rules.BPJSVersionID <= 0 || policy.VersionID <= 0 {
		return Result{}, ErrMissingRule
	}
	hourly := in.BaseSalary
	if policy.OvertimeWithAllowances {
		hourly = max(in.BPJSWage, in.BaseSalary)
	}
	overtime := overtimePay(hourly, in.OvertimeDays, in.RestDays, policy)
	gross := Round(in.BaseSalary+in.Allowances+overtime+in.THR+in.Adjustments, policy.RoundingUnit)
	if gross < 0 {
		return Result{}, ErrNothingLeft
	}
	result := Result{EmployeeID: in.EmployeeID, TaxVersionID: rules.TaxVersionID, BPJSVersionID: rules.BPJSVersionID, PolicyID: policy.VersionID, PTKPCode: in.PTKPCode, PTKPAnnual: ptkpAnnual, TERCategory: category, BaseSalary: in.BaseSalary, Allowances: in.Allowances, Overtime: overtime, THR: in.THR, Adjustments: in.Adjustments, Gross: gross, OtherDeductions: in.OtherDeductions, AttendanceDays: in.AttendanceDays, LeaveDays: in.LeaveDays, LeaveDaysExact: in.LeaveDaysExact, Items: in.Items}
	taxableEmployer, pension := Money(0), Money(0)
	for _, rule := range rules.BPJS {
		if rule.Program == "HEALTH" && !in.BPJSHealth || rule.Program != "HEALTH" && !in.BPJSEmployment {
			continue
		}
		base := in.BPJSWage
		if base < rule.WageFloor {
			base = rule.WageFloor
		}
		if rule.WageCap > 0 && base > rule.WageCap {
			base = rule.WageCap
		}
		contribution := Contribution{Program: rule.Program, WageBase: base, Employee: Percent(base, rule.EmployeeRateBPS), Employer: Percent(base, rule.EmployerRateBPS), EmployerTaxable: rule.EmployerTaxable}
		result.EmployeeBPJS += contribution.Employee
		result.EmployerBPJS += contribution.Employer
		if rule.Program == "JHT" || rule.Program == "JP" {
			pension += contribution.Employee
		}
		if rule.EmployerTaxable {
			taxableEmployer += contribution.Employer
		}
		result.Contributions = append(result.Contributions, contribution)
	}
	result.TaxableGross = max(gross-in.NotTaxable, 0) + taxableEmployer
	result.TERRateBPS, _ = FindTERRate(category, result.TaxableGross+in.Month.Gross, rules.TER)
	if result.TERRateBPS < 0 {
		return Result{}, ErrMissingRule
	}
	result.PPh21 = Percent(result.TaxableGross+in.Month.Gross, result.TERRateBPS) - in.Month.Withheld
	if in.Annual != nil {
		var err error
		if result.Annual, err = in.Annual.settle(ptkpAnnual, result.TaxableGross, pension, in.Religious); err != nil {
			return Result{}, err
		}
		result.PPh21, result.TERRateBPS = result.Annual.LastTaxPeriodPPh21, 0
	}
	// Tax cannot take more than there is; what is missing is named, and nobody goes without a payroll
	// for it. Deductions have to wait, though.
	left := gross - result.EmployeeBPJS - in.OtherDeductions
	if result.PPh21 > left && left >= 0 && in.OtherDeductions == 0 {
		result.Short, result.PPh21 = result.PPh21-left, left
	}
	result.NetPay = Round(left-result.PPh21, policy.RoundingUnit)
	if result.NetPay < 0 {
		return Result{}, ErrNothingLeft
	}
	return result, nil
}

func FindTERRate(category string, gross Money, brackets []TERBracket) (int64, bool) {
	// Rule brackets are ordered once by loadRules, rather than for every employee.
	for _, bracket := range brackets {
		if bracket.Category == category && gross > bracket.LowerBound && (bracket.UpperBound == nil || gross <= *bracket.UpperBound) {
			return bracket.RateBPS, true
		}
		if bracket.Category == category && gross == 0 && bracket.LowerBound == 0 {
			return bracket.RateBPS, true
		}
	}
	return -1, false
}

// OvertimePay is the pay for the overtime of one day, on a rest day or holiday or on another.
func OvertimePay(base Money, minutes int64, rest bool, policy Policy) Money {
	if rest {
		return overtimePay(base, nil, []int64{minutes}, policy)
	}
	return overtimePay(base, []int64{minutes}, nil, policy)
}

func overtimePay(base Money, days, restDays []int64, policy Policy) Money {
	if base <= 0 || policy.OvertimeDivisor <= 0 {
		return 0
	}
	if policy.RestHours <= 0 {
		days, restDays = slices.Concat(days, restDays), nil
	}
	var weighted int64 // minutes times their rates
	for _, minutes := range days {
		if minutes > 0 {
			weighted += min(minutes, 60)*policy.FirstHourMultiplierBPS + max(minutes-60, 0)*policy.SubsequentHourMultiplierBPS
		}
	}
	for _, minutes := range restDays {
		if minutes > 0 {
			first := min(minutes, policy.RestHours*60)
			next := min(minutes-first, 60)
			weighted += first*policy.RestFirstBPS + next*policy.RestNextBPS + (minutes-first-next)*policy.RestLaterBPS
		}
	}
	// Combine before division to retain sub-hour precision, then round once.
	return Round(Money(divRoundHalfAway(int64(base)*weighted, policy.OvertimeDivisor*60*10000)), policy.RoundingUnit)
}

func THRAmount(monthlyBase Money, serviceMonths int64) Money {
	if monthlyBase <= 0 || serviceMonths <= 0 {
		return 0
	}
	if serviceMonths >= 12 {
		return monthlyBase
	}
	return Money(divRoundHalfAway(int64(monthlyBase)*serviceMonths, 12))
}

func Percent(value Money, rateBPS int64) Money {
	return Money(divRoundHalfAway(int64(value)*rateBPS, 10000))
}

func Round(value, unit Money) Money {
	if unit <= 1 {
		return value
	}
	return Money(divRoundHalfAway(int64(value), int64(unit))) * unit
}

func divRoundHalfAway(numerator, denominator int64) int64 {
	if denominator <= 0 {
		return 0
	}
	if numerator < 0 {
		return -((-numerator + denominator/2) / denominator)
	}
	return (numerator + denominator/2) / denominator
}

// normalizeLeaveDays parses a NUMERIC leave-day total and returns the value
// rounded half away from zero (as PostgreSQL's ::bigint did) plus a canonical
// decimal string such as "1.5". Leave days never affect pay.
func normalizeLeaveDays(raw string) (int64, string, error) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, "", fmt.Errorf("invalid leave days %q", raw)
	}
	return int64(math.Round(value)), strconv.FormatFloat(value, 'f', -1, 64), nil
}
