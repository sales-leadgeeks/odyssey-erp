package fx

import (
	"math"
	"strconv"
)

// FromLegacyFloat converts a compatibility float at an input/output boundary
// into an exact Decimal. Callers must do all accounting arithmetic afterward
// with Decimal; this is not a license to perform calculations in float64.
func FromLegacyFloat(value float64, scale int) (Decimal, error) {
	return ParseDecimal(strconv.FormatFloat(value, 'f', scale, 64))
}

// Older interfaces carry quantities, prices and amounts as float64. The functions below calculate with the decimal
// numbers that these stand for, and round halves away from zero as PostgreSQL does. In float64, 1.005*100 is a little
// less than 100.5, and half a cent is lost.

// Exact is the decimal number that a value stands for: the shortest that reads back as the same float64. The value has
// to be finite.
func Exact(value float64) Decimal { return MustDecimal(strconv.FormatFloat(value, 'f', -1, 64)) }

func finite(values ...float64) bool {
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

// RoundFloat rounds a value. One that is not a number stays that, and the database refuses it.
func RoundFloat(value float64, scale int) float64 {
	if !finite(value) {
		return math.NaN()
	}
	return Exact(value).Round(scale).Float64()
}

// Product is a times b, rounded.
func Product(a, b float64, scale int) float64 {
	if !finite(a, b) {
		return math.NaN()
	}
	return Exact(a).Mul(Exact(b)).Round(scale).Float64()
}

// Prorate is the part of an amount that part has in whole, rounded.
func Prorate(amount, part, whole float64, scale int) float64 {
	if !finite(amount, part, whole) || whole == 0 {
		return math.NaN()
	}
	return Exact(amount).Mul(Exact(part)).Div(Exact(whole)).Round(scale).Float64()
}
