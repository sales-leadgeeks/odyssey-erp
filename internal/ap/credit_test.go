package ap

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// billedLine is a posted line of 11% tax, of which nothing has been credited.
func billedLine(t *testing.T, id, invoice, receiptLine int64, quantity, price float64) billedGoods {
	value, err := lineAmounts(quantity, price, 0, 11)
	require.NoError(t, err)
	return billedGoods{ID: id, InvoiceID: invoice, GRNLineID: receiptLine, POID: 5, ProductID: 7, UnitPrice: price, TaxPct: 11, Quantity: fx.MustDecimal(fmt.Sprint(quantity)), Left: value}
}

func backFrom(receiptLine int64, returned, kept, keptOfOrder string) returnedGoods {
	d := fx.MustDecimal
	return returnedGoods{ID: receiptLine * 10, GRNLineID: receiptLine, ProductID: 7, POID: 5, Returned: d(returned), Kept: d(kept), KeptOfOrder: d(keptOfOrder)}
}

func TestCredit(t *testing.T) {
	bill := func(lines ...billedGoods) []billedGoods { return lines }
	for name, test := range map[string]struct {
		returned []returnedGoods
		billed   []billedGoods
		want     string // line x quantity = total
		invoice  int64
		err      error
	}{
		"part of a receipt":                      {[]returnedGoods{backFrom(1, "4", "6", "6")}, bill(billedLine(t, 1, 1, 1, 10, 1000)), "1x4=4440.00", 1, nil},
		"while another receipt is not billed":    {[]returnedGoods{backFrom(1, "4", "6", "16")}, bill(billedLine(t, 1, 1, 1, 10, 1000)), "1x4=4440.00", 1, nil},
		"it was not billed yet":                  {[]returnedGoods{backFrom(1, "4", "6", "6")}, nil, "", 0, ErrNotBilled},
		"only what was kept was billed":          {[]returnedGoods{backFrom(1, "4", "6", "6")}, bill(billedLine(t, 1, 1, 1, 6, 1000)), "", 0, ErrNotBilled},
		"some of it was billed":                  {[]returnedGoods{backFrom(1, "4", "6", "6")}, bill(billedLine(t, 1, 1, 1, 8, 1000)), "1x2=2220.00", 1, nil},
		"one receipt line at two prices, all":    {[]returnedGoods{backFrom(1, "10", "0", "0")}, bill(billedLine(t, 1, 1, 1, 5, 2000), billedLine(t, 2, 1, 1, 5, 1000)), "2x5=5550.00 1x5=11100.00", 1, nil},
		"one receipt line at two prices, most":   {[]returnedGoods{backFrom(1, "6", "4", "4")}, bill(billedLine(t, 1, 1, 1, 5, 2000), billedLine(t, 2, 1, 1, 5, 1000)), "2x5=5550.00 1x1=2220.00", 1, nil},
		"billed from the order":                  {[]returnedGoods{backFrom(1, "4", "6", "6")}, bill(billedLine(t, 1, 1, 0, 10, 1000)), "1x4=4440.00", 1, nil},
		"billed from the order, less than came":  {[]returnedGoods{backFrom(1, "4", "6", "16")}, bill(billedLine(t, 1, 1, 0, 10, 1000)), "", 0, ErrNotBilled},
		"billed from the order, on two invoices": {[]returnedGoods{backFrom(1, "8", "2", "2")}, bill(billedLine(t, 1, 1, 0, 5, 1000), billedLine(t, 2, 2, 0, 5, 1000)), "", 0, ErrSeveralInvoices},
		"one of two invoices is enough":          {[]returnedGoods{backFrom(1, "4", "6", "6")}, bill(billedLine(t, 1, 1, 0, 5, 1000), billedLine(t, 2, 2, 0, 5, 1000)), "2x4=4440.00", 2, nil},
		"two lines of the return, one of a bill": {[]returnedGoods{backFrom(1, "3", "0", "2"), backFrom(1, "4", "0", "2")}, bill(billedLine(t, 1, 1, 1, 5, 1000)), "1x3=3330.00 1x2=2220.00", 1, nil},
	} {
		lines, invoice, err := credit(test.returned, test.billed)
		require.ErrorIs(t, err, test.err, name)
		require.Equal(t, test.invoice, invoice, name)
		got := ""
		for i, line := range lines {
			if i > 0 {
				got += " "
			}
			got += fmt.Sprintf("%dx%v=%.2f", *line.APInvoiceLineID, line.Quantity, cents(line.value.total.Float64()))
		}
		require.Equal(t, test.want, got, name)
	}

	// Three at 10.05 cost 33.47 with tax. One at a time, the last one takes what is left.
	left := billedLine(t, 1, 1, 1, 3, 10.05)
	var totals []string
	for kept := 2; kept >= 0; kept-- {
		lines, _, err := credit([]returnedGoods{backFrom(1, "1", fmt.Sprint(kept), fmt.Sprint(kept))}, []billedGoods{left})
		require.NoError(t, err)
		value := lines[0].value
		left.Quantity = left.Quantity.Sub(fx.MustDecimal("1"))
		left.Left = amounts{left.Left.net.Sub(value.net), left.Left.tax.Sub(value.tax), left.Left.total.Sub(value.total)}
		totals = append(totals, fmt.Sprintf("%.2f", value.total.Float64()))
	}
	require.Equal(t, []string{"11.16", "11.16", "11.15"}, totals)
	require.True(t, left.Left.total.IsZero())
}
