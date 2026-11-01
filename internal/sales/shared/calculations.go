package shared

import (
	"fmt"
	"math"
	"strconv"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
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

// moneyColumnLimit is the first magnitude NUMERIC(18,2) (max
// 9999999999999999.99) cannot hold; float64 has no value between that maximum
// and 1e16.
const moneyColumnLimit = 1e16

func fitsMoneyColumn(f float64) bool { return math.Abs(f) < moneyColumnLimit }

// CheckLineAmounts refuses line (1-based) when a computed amount of it does
// not fit the NUMERIC(18,2) columns, however small its inputs are on their
// own (quantity x price). NaN does not fit either.
func CheckLineAmounts(line int, discountAmount, taxAmount, lineTotal, netAmount float64) error {
	for _, v := range []float64{discountAmount, taxAmount, lineTotal, netAmount} {
		if !fitsMoneyColumn(v) {
			return appshared.NewValidationError(fmt.Sprintf("lines[%d]", line-1), "amount is too large")
		}
	}
	return nil
}

// CheckHeaderAmounts refuses a document whose summed header amounts do not
// fit the NUMERIC(18,2) columns.
func CheckHeaderAmounts(subtotal, taxAmount, totalAmount float64) error {
	for _, h := range []struct {
		field string
		value float64
	}{{"subtotal", subtotal}, {"tax_amount", taxAmount}, {"total_amount", totalAmount}} {
		if !fitsMoneyColumn(h.value) {
			return appshared.NewValidationError(h.field, "is too large")
		}
	}
	return nil
}
