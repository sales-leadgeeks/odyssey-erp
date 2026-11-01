package shared

import (
	"strconv"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Money amounts in sales documents are stored as NUMERIC(18,2) but travel
// through the domain as float64 for compatibility. All arithmetic here is done
// in fx.Decimal and rounded half-up to two decimals, matching AR's rounding
// (internal/ar/service.go). A later ADR may move the domain types to
// fx.Decimal directly; no column or type migration is done now.

const moneyScale = 2

// legacyScale is the number of fractional digits used when lifting a float64
// into a Decimal; it absorbs binary representation noise (20.10 -> 20.100000).
const legacyScale = 6

func toDecimal(f float64) fx.Decimal {
	d, err := fx.FromLegacyFloat(f, legacyScale)
	if err != nil {
		return fx.Decimal{}
	}
	return d
}

func toFloat(d fx.Decimal) float64 {
	f, _ := strconv.ParseFloat(d.Round(moneyScale).String(), 64)
	return f
}

// Round2 rounds f half-up to two decimals using exact decimal arithmetic.
func Round2(f float64) float64 {
	return toFloat(toDecimal(f))
}

// SumMoney adds already-rounded amounts exactly and rounds the result to two
// decimals, so header totals equal the sum of their line values.
func SumMoney(values []float64) float64 {
	sum := toDecimal(0)
	for _, v := range values {
		sum = sum.Add(toDecimal(v).Round(moneyScale))
	}
	return toFloat(sum)
}

// CalculateLineTotals returns discount, tax, line total and net amount
// (quantity x price - discount), each rounded to two decimals. Tax is computed
// on the rounded net amount.
func CalculateLineTotals(quantity, unitPrice, discountPercent, taxPercent float64) (discountAmount, taxAmount, lineTotal, netAmount float64) {
	hundred := toDecimal(100)
	gross := toDecimal(quantity).Mul(toDecimal(unitPrice))
	discount := gross.Mul(toDecimal(discountPercent)).Div(hundred).Round(moneyScale)
	net := gross.Sub(discount).Round(moneyScale)
	tax := net.Mul(toDecimal(taxPercent)).Div(hundred).Round(moneyScale)
	total := net.Add(tax)
	return toFloat(discount), toFloat(tax), toFloat(total), toFloat(net)
}
