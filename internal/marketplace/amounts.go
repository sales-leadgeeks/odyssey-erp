package marketplace

import (
	"strconv"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
)

// A shop says what the discount and the tax of a line come to. A line of a sales order has a price with two decimals and
// both in per cent, and rounds for itself. The same amounts can mostly be written as one such line, or as two whose prices
// differ by a cent. Where they cannot, the nearest is returned: the caller compares the sums of the order.

// part is a line of a sales order, with what the sales service will make of it.
type part struct {
	quantity              int64
	price, discount, rate fx.Decimal // the last two in per cent
	total, tax            fx.Decimal
}

var (
	hundred = fx.MustDecimal("100")
	cent    = fx.MustDecimal("0.01")
)

func whole(n int64) fx.Decimal { return number(strconv.FormatInt(n, 10)) }

func counted(quantity int64, price, discount, rate fx.Decimal) part {
	discount, rate = discount.Round(2), rate.Round(2) // as the columns do
	_, tax, total, _ := salesshared.CalculateLineTotals(float64(quantity), price.Float64(), discount.Float64(), rate.Float64())
	return part{quantity: quantity, price: price, discount: discount, rate: rate, total: fx.Exact(total), tax: fx.Exact(tax)}
}

// split divides an amount among pieces, to the cent.
func split(quantity int64, net, rate fx.Decimal) []part {
	text, _, _ := strings.Cut(net.Mul(hundred).Round(0).String(), ".")
	cents, err := strconv.ParseInt(text, 10, 64)
	if err != nil || cents < 0 {
		return nil
	}
	each, dearer := cents/quantity, cents%quantity
	parts := []part{counted(quantity-dearer, whole(each).Div(hundred), fx.Decimal{}, rate)}
	if dearer > 0 {
		parts = append(parts, counted(dearer, whole(each+1).Div(hundred), fx.Decimal{}, rate))
	}
	return parts
}

func sums(parts []part) (total, tax fx.Decimal) {
	for _, p := range parts {
		total, tax = total.Add(p.total), tax.Add(p.tax)
	}
	return total, tax
}

func distance(a, b fx.Decimal) fx.Decimal {
	if d := a.Sub(b); d.Cmp(fx.Decimal{}) > 0 {
		return d
	}
	return b.Sub(a)
}

// represent writes what is left of a line of a shop as lines of a sales order. It returns none if that makes no sense: less
// than nothing to pay, or an amount that is too large.
func represent(line connectors.ShopLine, taxesIncluded bool) []part {
	left := whole(line.Quantity).Div(whole(line.Ordered)) // of what the amounts are for
	price, discount := number(line.Price), number(line.Discount).Mul(left)
	var tax, rate fx.Decimal
	for _, t := range line.Taxes {
		tax, rate = tax.Add(number(t.Amount).Mul(left)), rate.Add(number(t.Rate).Mul(hundred))
	}
	gross := price.Mul(whole(line.Quantity))
	net := gross.Sub(discount)
	if taxesIncluded {
		net = net.Sub(tax)
	}
	none := fx.Decimal{}
	if price.Cmp(none) < 0 || net.Cmp(none) < 0 || tax.Cmp(none) < 0 || rate.Cmp(none) < 0 {
		return nil
	}
	total := net.Add(tax)
	var best []part
	var off, taxOff fx.Decimal
	consider := func(parts []part) {
		if len(parts) == 0 {
			return
		}
		t, x := sums(parts)
		t, x = distance(t, total), distance(x, tax)
		if better := t.Cmp(off); best == nil || better < 0 || better == 0 && x.Cmp(taxOff) < 0 {
			best, off, taxOff = parts, t, x
		}
	}
	// As the shop shows it, if that comes to the same.
	if !taxesIncluded && price.Round(2).Cmp(price) == 0 {
		percent := none
		if !gross.IsZero() {
			percent = discount.Div(gross).Mul(hundred)
		}
		consider([]part{counted(line.Quantity, price, percent, rate)})
	}
	consider(split(line.Quantity, net, rate))
	// So that it comes to the total with the tax, if the shop has only rounded in another way: it is no other price.
	if from := total.Div(rate.Div(hundred).Add(whole(1))); distance(from, net).Cmp(whole(1)) <= 0 {
		for _, near := range []fx.Decimal{from, from.Add(cent), from.Sub(cent)} {
			consider(split(line.Quantity, near, rate))
		}
	}
	return best
}
