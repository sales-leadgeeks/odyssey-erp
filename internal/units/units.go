// Package units knows in which units a product is bought and sold, and what a quantity or a price in one of them is in
// another. Everything that counts, stock and planning above all, does so in the base unit of the product.
package units

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Unit is a further unit of a product: one of it is Num/Den of the base unit. The zero value is the base unit itself.
type Unit struct {
	ID       int64
	Name     string
	Num, Den int64
}

// Base says whether it is the base unit.
func (u Unit) Base() bool { return u.ID == 0 }

func (u Unit) factor() *big.Rat {
	if u.Base() {
		return big.NewRat(1, 1)
	}
	return big.NewRat(u.Num, u.Den)
}

func decimal(r *big.Rat) fx.Decimal {
	return fx.MustDecimal(r.Num().String()).Div(fx.MustDecimal(r.Denom().String()))
}

// Written is a line as somebody has written it. In the base unit it is the zero value: the line has all of it already.
type Written struct {
	Unit
	Quantity float64 // in the unit
	Price    float64 // for one of the unit
}

// Count and Each write the quantity and the price for documents, as short as they are, a price with its cents.
func (w Written) Count() string { return strconv.FormatFloat(w.Quantity, 'f', -1, 64) }

// Each is the price.
func (w Written) Each() string {
	short := strconv.FormatFloat(w.Price, 'f', -1, 64)
	if _, cents, _ := strings.Cut(short, "."); len(cents) > 2 {
		return short
	}
	return strconv.FormatFloat(w.Price, 'f', 2, 64)
}

// places are the decimals of quantities.
const places = 4

// ToBase is a quantity of the unit in the base unit. One that does not come out in four decimals is refused, with the
// nearest that do.
func (u Unit) ToBase(quantity float64, base string) (float64, error) {
	exact, _ := new(big.Rat).SetString(fx.Exact(quantity).String())
	if u.Base() {
		if !comesOut(exact) {
			return 0, notWhole(quantity, base, base, u)
		}
		return quantity, nil
	}
	converted := new(big.Rat).Mul(exact, u.factor())
	if !comesOut(exact) || !comesOut(converted) {
		return 0, notWhole(quantity, u.Name, base, u)
	}
	return decimal(converted).Float64(), nil
}

var scale = big.NewInt(10000)

func comesOut(r *big.Rat) bool {
	return new(big.Rat).Mul(r, new(big.Rat).SetInt(scale)).IsInt()
}

// notWhole names the quantities below and above that come out: of the unit and of the base unit at the same time.
func notWhole(quantity float64, unit, base string, u Unit) error {
	exact, _ := new(big.Rat).SetString(fx.Exact(quantity).String())
	// In ten-thousandths: n of the unit are n*num/den of the base unit, so n has to be a multiple of den, but for what
	// num and den have in common.
	common := new(big.Int).GCD(nil, nil, u.factor().Num(), u.factor().Denom())
	step := new(big.Int).Div(u.factor().Denom(), common)
	in := new(big.Rat).Mul(exact, new(big.Rat).SetInt(scale))
	in.Quo(in, new(big.Rat).SetInt(step))
	below := new(big.Int).Div(in.Num(), in.Denom()) // rounds down, as quantities are above zero
	name := func(n *big.Int) string {
		of := new(big.Rat).SetFrac(new(big.Int).Mul(n, step), scale)
		text := plain(of) + " " + unit
		if !u.Base() {
			text += " (" + plain(new(big.Rat).Mul(of, u.factor())) + " " + base + ")"
		}
		return text
	}
	above := name(new(big.Int).Add(below, big.NewInt(1)))
	if below.Sign() <= 0 {
		return shared.NewValidationError("", fmt.Sprintf("Jumlah ini tidak pas dalam %s; yang terdekat %s / This quantity does not come out in %s; the nearest is %s", base, above, base, above))
	}
	return shared.NewValidationError("", fmt.Sprintf("Jumlah ini tidak pas dalam %s; yang terdekat %s atau %s / This quantity does not come out in %s; the nearest are %s or %s", base, name(below), above, base, name(below), above))
}

func plain(r *big.Rat) string {
	return strings.TrimSuffix(strings.TrimRight(r.FloatString(places), "0"), ".")
}

// FromBase is a quantity of the base unit in the unit, and whether it comes out in four decimals.
func (u Unit) FromBase(quantity float64) (float64, bool) {
	exact, _ := new(big.Rat).SetString(fx.Exact(quantity).String())
	converted := new(big.Rat).Quo(exact, u.factor())
	return decimal(converted).Float64(), comesOut(converted)
}

// PriceFrom is the price of one of the unit if one of another costs price, with that many decimals. It is what stands on a
// document, and what its totals are made of.
func (u Unit) PriceFrom(other Unit, price fx.Decimal, decimals int) fx.Decimal {
	return price.Mul(decimal(u.factor())).Div(decimal(other.factor())).Round(decimals)
}

// Factor says how much one of it is: "12 PCS", or "1/3 KG".
func (u Unit) Factor(base string) string { return decimalText(u.factor()) + " " + base }

func decimalText(r *big.Rat) string {
	if comesOut(r) {
		return plain(r)
	}
	return r.RatString()
}

// Part is what a part of something costs whose whole costs value: what all parts up to this one cost, rounded to cents, less
// what the others have. So each part makes up for the rounding of those before it, and all of them together are value. It is
// never below zero, whatever the others have.
func Part(value, whole, others, othersValue, quantity fx.Decimal) fx.Decimal {
	part := value.Mul(others.Add(quantity)).Div(whole).Round(2).Sub(othersValue).Round(2)
	if part.Cmp(fx.Decimal{}) < 0 {
		return fx.MustDecimal("0")
	}
	return part
}
