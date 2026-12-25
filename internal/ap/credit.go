package ap

import (
	"cmp"
	"slices"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// returnedGoods is what went back to a supplier of one line of a receipt.
type returnedGoods struct {
	ID, GRNLineID, ProductID, POID int64
	Returned                       fx.Decimal
	Kept                           fx.Decimal // of the line of the receipt, after all returns
	KeptOfOrder                    fx.Decimal // of the product in the whole order
}

// billedGoods is a line of a posted invoice, with what debit notes have left of it.
type billedGoods struct {
	ID, InvoiceID, GRNLineID, POID, ProductID int64
	Description                               string
	UnitPrice, DiscountPct, TaxPct            float64
	Quantity                                  fx.Decimal
	Left                                      amounts
}

// credit returns the lines of the debit note for a return, and the invoice that it is about: the
// supplier has to credit what was billed beyond what was kept. A return of goods that were
// not billed yet needs no note, the invoice will be about less.
//
// An invoice says which line of a receipt it bills, or only which order. What was billed last
// is credited first. A note that takes the rest of a line takes the rest of its money, too, so
// that rounding leaves nothing behind.
func credit(returned []returnedGoods, billed []billedGoods) ([]CreateAPDebitNoteLineInput, int64, error) {
	of := func(invoice int64) ([]CreateAPDebitNoteLineInput, fx.Decimal) { // 0 is any
		zero := fx.MustDecimal("0")
		left := slices.Clone(billed)
		slices.SortFunc(left, func(a, b billedGoods) int { return cmp.Compare(b.ID, a.ID) })
		var lines []CreateAPDebitNoteLineInput
		total := zero
		for _, r := range returned {
			linked := func(b billedGoods) bool { return b.GRNLineID == r.GRNLineID }
			takes, kept := linked, r.Kept
			all := zero
			if slices.ContainsFunc(left, linked) {
				for _, b := range left {
					if linked(b) {
						all = all.Add(b.Quantity)
					}
				}
			} else {
				ordered := func(b billedGoods) bool { return r.POID != 0 && b.POID == r.POID && b.ProductID == r.ProductID }
				for _, b := range left {
					if ordered(b) {
						all = all.Add(b.Quantity)
					}
				}
				takes, kept = func(b billedGoods) bool { return ordered(b) && b.GRNLineID == 0 }, r.KeptOfOrder
			}
			rest := least(r.Returned, all.Sub(kept))
			for i := range left {
				b := &left[i]
				if !takes(*b) || invoice != 0 && b.InvoiceID != invoice {
					continue
				}
				quantity := least(rest, b.Quantity)
				if quantity.Cmp(zero) <= 0 {
					continue
				}
				value := b.Left
				if quantity.Cmp(b.Quantity) < 0 {
					part, err := lineAmounts(quantity.Float64(), b.UnitPrice, b.DiscountPct, b.TaxPct)
					if err != nil {
						continue
					}
					value = amounts{net: least(part.net, b.Left.net), tax: least(part.tax, b.Left.tax)}
					value.total = value.net.Add(value.tax)
				}
				b.Quantity, rest, total = b.Quantity.Sub(quantity), rest.Sub(quantity), total.Add(quantity)
				b.Left = amounts{b.Left.net.Sub(value.net), b.Left.tax.Sub(value.tax), b.Left.total.Sub(value.total)}
				lines = append(lines, CreateAPDebitNoteLineInput{APInvoiceLineID: &b.ID, GoodsReturnGRNLineID: &r.ID, ProductID: r.ProductID, Description: b.Description,
					Quantity: quantity.Float64(), UnitPrice: b.UnitPrice, DiscountPct: b.DiscountPct, TaxPct: b.TaxPct, value: value})
			}
		}
		return lines, total
	}
	_, whole := of(0)
	if whole.IsZero() {
		return nil, 0, ErrNotBilled
	}
	var invoices []int64
	for _, b := range billed {
		if !slices.Contains(invoices, b.InvoiceID) {
			invoices = append(invoices, b.InvoiceID)
		}
	}
	slices.Sort(invoices)
	for _, invoice := range slices.Backward(invoices) {
		if lines, total := of(invoice); total.Cmp(whole) == 0 {
			return lines, invoice, nil
		}
	}
	return nil, 0, ErrSeveralInvoices
}

func least(a, b fx.Decimal) fx.Decimal {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}
