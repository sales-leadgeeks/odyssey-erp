package ap

import (
	"cmp"
	"slices"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// returnedGoods is what went back to a supplier of one line of a receipt.
type returnedGoods struct {
	ID, GRNLineID, ProductID, POID int64
	Returned                       fx.Decimal // and is on no debit note
	Kept                           fx.Decimal // of the line of the receipt, after all returns
	Unbilled                       fx.Decimal // kept of the product in the whole order, and on no invoice for its receipt
}

// billedGoods is a line of a posted invoice, with what debit notes have left of it.
type billedGoods struct {
	ID, InvoiceID, GRNLineID, POID, ProductID int64
	Description                               string
	UnitPrice, DiscountPct, TaxPct            float64
	Quantity                                  fx.Decimal
	Left                                      amounts
	Written                                   units.Written
	Whole, Net                                fx.Decimal // the quantity and the amount of the line, before any note
}

// credit returns the lines of the debit notes for a return, by invoice: the supplier has to
// credit what was billed beyond what was kept. A return of goods that were not billed yet needs
// no note, the invoice will be about less.
//
// An invoice says which line of a receipt it bills, or only which order. The first is compared
// with what was kept of the receipt, the second with what was kept of the order and not billed
// by the first. What was billed last is credited first. A note that takes the rest of a line
// takes the rest of its money, too, so that rounding leaves nothing behind.
func credit(returned []returnedGoods, billed []billedGoods) (map[int64][]CreateAPDebitNoteLineInput, error) {
	zero := fx.MustDecimal("0")
	left := slices.Clone(billed)
	slices.SortFunc(left, func(a, b billedGoods) int { return cmp.Compare(b.ID, a.ID) })
	lines := map[int64][]CreateAPDebitNoteLineInput{}
	for _, r := range returned {
		rest := r.Returned
		take := func(kept fx.Decimal, of func(billedGoods) bool) error {
			excess := zero.Sub(kept)
			for _, b := range left {
				if of(b) {
					excess = excess.Add(b.Quantity)
				}
			}
			for i := range left {
				b := &left[i]
				quantity := least(least(rest, excess), b.Quantity)
				if !of(*b) || quantity.Cmp(zero) <= 0 {
					continue
				}
				value := b.Left
				if quantity.Cmp(b.Quantity) < 0 {
					part, err := lineAmounts(quantity.Float64(), b.UnitPrice, b.DiscountPct, b.TaxPct)
					if err != nil {
						return err
					}
					if !b.Written.Base() { // its part of the line, which can have a cent of the order
						part.net = units.Part(b.Net, b.Whole, b.Whole.Sub(b.Quantity), b.Net.Sub(b.Left.net), quantity)
						part.tax = part.net.Mul(fx.Exact(b.TaxPct)).Div(fx.MustDecimal("100")).Round(2)
					}
					value = amounts{net: least(part.net, b.Left.net), tax: least(part.tax, b.Left.tax)}
					value.total = value.net.Add(value.tax)
				}
				b.Quantity, rest, excess = b.Quantity.Sub(quantity), rest.Sub(quantity), excess.Sub(quantity)
				b.Left = amounts{b.Left.net.Sub(value.net), b.Left.tax.Sub(value.tax), b.Left.total.Sub(value.total)}
				var written units.Written
				if of, ok := b.Written.FromBase(quantity.Float64()); ok && !b.Written.Base() {
					written = units.Written{Unit: b.Written.Unit, Quantity: of, Price: b.Written.Price}
				}
				lines[b.InvoiceID] = append(lines[b.InvoiceID], CreateAPDebitNoteLineInput{APInvoiceLineID: &b.ID, GoodsReturnGRNLineID: &r.ID, ProductID: r.ProductID, Description: b.Description,
					Quantity: quantity.Float64(), UnitPrice: b.UnitPrice, DiscountPct: b.DiscountPct, TaxPct: b.TaxPct, Written: written, value: value})
			}
			return nil
		}
		if err := take(r.Kept, func(b billedGoods) bool { return b.GRNLineID == r.GRNLineID }); err != nil {
			return nil, err
		}
		if r.POID == 0 {
			continue
		}
		if err := take(r.Unbilled, func(b billedGoods) bool { return b.GRNLineID == 0 && b.POID == r.POID && b.ProductID == r.ProductID }); err != nil {
			return nil, err
		}
	}
	if len(lines) == 0 {
		return nil, ErrNotBilled
	}
	return lines, nil
}

func least(a, b fx.Decimal) fx.Decimal {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}
