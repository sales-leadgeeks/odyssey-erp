package ap

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// billedLine is a posted line of 11% tax, of which nothing has been credited.
func billedLine(t *testing.T, id, invoice, receiptLine int64, quantity, price float64) billedGoods {
	value, err := lineAmounts(quantity, price, 0, 11)
	require.NoError(t, err)
	return billedGoods{ID: id, InvoiceID: invoice, GRNLineID: receiptLine, POID: 5, ProductID: 7, UnitPrice: price, TaxPct: 11, Quantity: fx.MustDecimal(fmt.Sprint(quantity)), Left: value}
}

func backFrom(receiptLine int64, returned, kept, unbilled string) returnedGoods {
	d := fx.MustDecimal
	return returnedGoods{ID: receiptLine * 10, GRNLineID: receiptLine, ProductID: 7, POID: 5, Returned: d(returned), Kept: d(kept), Unbilled: d(unbilled)}
}

func TestCredit(t *testing.T) {
	bill := func(lines ...billedGoods) []billedGoods { return lines }
	back := func(lines ...returnedGoods) []returnedGoods { return lines }
	for name, test := range map[string]struct {
		returned []returnedGoods
		billed   []billedGoods
		want     string // invoice: line x quantity = total
	}{
		"part of a receipt":                      {back(backFrom(1, "4", "6", "0")), bill(billedLine(t, 1, 1, 1, 10, 1000)), "1: 1x4=4440.00"},
		"while another receipt is not billed":    {back(backFrom(1, "4", "6", "10")), bill(billedLine(t, 1, 1, 1, 10, 1000)), "1: 1x4=4440.00"},
		"it was not billed yet":                  {back(backFrom(1, "4", "6", "6")), nil, ""},
		"only what was kept was billed":          {back(backFrom(1, "4", "6", "0")), bill(billedLine(t, 1, 1, 1, 6, 1000)), ""},
		"some of it was billed":                  {back(backFrom(1, "4", "6", "0")), bill(billedLine(t, 1, 1, 1, 8, 1000)), "1: 1x2=2220.00"},
		"more was billed than arrived":           {back(backFrom(1, "4", "6", "0")), bill(billedLine(t, 1, 1, 1, 12, 1000)), "1: 1x4=4440.00"},
		"one receipt line at two prices, all":    {back(backFrom(1, "10", "0", "0")), bill(billedLine(t, 1, 1, 1, 5, 2000), billedLine(t, 2, 1, 1, 5, 1000)), "1: 2x5=5550.00 1x5=11100.00"},
		"one receipt line at two prices, most":   {back(backFrom(1, "6", "4", "0")), bill(billedLine(t, 1, 1, 1, 5, 2000), billedLine(t, 2, 1, 1, 5, 1000)), "1: 2x5=5550.00 1x1=2220.00"},
		"billed from the order":                  {back(backFrom(1, "4", "6", "6")), bill(billedLine(t, 1, 1, 0, 10, 1000)), "1: 1x4=4440.00"},
		"billed from the order, less than came":  {back(backFrom(1, "4", "6", "16")), bill(billedLine(t, 1, 1, 0, 10, 1000)), ""},
		"billed from the order, on two invoices": {back(backFrom(1, "8", "2", "2")), bill(billedLine(t, 1, 1, 0, 5, 1000), billedLine(t, 2, 2, 0, 5, 1000)), "1: 1x3=3330.00; 2: 2x5=5550.00"},
		"one of two invoices is enough":          {back(backFrom(1, "4", "6", "6")), bill(billedLine(t, 1, 1, 0, 5, 1000), billedLine(t, 2, 2, 0, 5, 1000)), "2: 2x4=4440.00"},
		"for the receipt and from the order":     {back(backFrom(1, "4", "6", "0")), bill(billedLine(t, 1, 1, 1, 6, 1000), billedLine(t, 2, 2, 0, 4, 1000)), "2: 2x4=4440.00"},
		"both, and more goes back":               {back(backFrom(1, "7", "3", "0")), bill(billedLine(t, 1, 1, 1, 6, 1000), billedLine(t, 2, 2, 0, 4, 1000)), "1: 1x3=3330.00; 2: 2x4=4440.00"},
		"two lines of the return":                {back(backFrom(1, "3", "0", "0"), backFrom(1, "4", "0", "0")), bill(billedLine(t, 1, 1, 1, 5, 1000)), "1: 1x3=3330.00 1x2=2220.00"},
		"two receipts, one goes back":            {back(backFrom(2, "5", "0", "0")), bill(billedLine(t, 1, 1, 1, 5, 1000), billedLine(t, 2, 1, 2, 5, 1000)), "1: 2x5=5550.00"},
	} {
		notes, err := credit(test.returned, test.billed)
		if test.want == "" {
			require.ErrorIs(t, err, ErrNotBilled, name)
			continue
		}
		require.NoError(t, err, name)
		var got []string
		for _, invoice := range slices.Sorted(maps.Keys(notes)) {
			text := fmt.Sprintf("%d:", invoice)
			for _, line := range notes[invoice] {
				text += fmt.Sprintf(" %dx%v=%.2f", *line.APInvoiceLineID, line.Quantity, line.value.total.Float64())
			}
			got = append(got, text)
		}
		require.Equal(t, test.want, strings.Join(got, "; "), name)
	}

	// Three at 10.05 cost 33.47 with tax. One at a time, the last one takes what is left.
	left := billedLine(t, 1, 1, 1, 3, 10.05)
	var totals []string
	for kept := 2; kept >= 0; kept-- {
		notes, err := credit([]returnedGoods{backFrom(1, "1", fmt.Sprint(kept), fmt.Sprint(kept))}, []billedGoods{left})
		require.NoError(t, err)
		value := notes[1][0].value
		left.Quantity = left.Quantity.Sub(fx.MustDecimal("1"))
		left.Left = amounts{left.Left.net.Sub(value.net), left.Left.tax.Sub(value.tax), left.Left.total.Sub(value.total)}
		totals = append(totals, fmt.Sprintf("%.2f", value.total.Float64()))
	}
	require.Equal(t, []string{"11.16", "11.16", "11.15"}, totals)
	require.True(t, left.Left.total.IsZero())
}

// TestACartonIsCreditedByThePiece: a dozen was billed for 0.18, and no piece of it is credited for more than two cents or
// for less than one.
func TestACartonIsCreditedByThePiece(t *testing.T) {
	d := fx.MustDecimal
	line := billedGoods{ID: 1, InvoiceID: 1, GRNLineID: 1, ProductID: 7, UnitPrice: 0.015, Quantity: d("12"), Left: amounts{d("0.18"), d("0"), d("0.18")},
		Written: units.Written{Unit: units.Unit{ID: 1, Name: "CTN", Num: 12, Den: 1}, Quantity: 1, Price: 0.18}, Whole: d("12"), Net: d("0.18")}
	for i := range 12 {
		kept := line.Quantity.Sub(d("1"))
		lines, err := credit([]returnedGoods{{ID: 1, GRNLineID: 1, ProductID: 7, Returned: d("1"), Kept: kept}}, []billedGoods{line})
		require.NoError(t, err)
		value := lines[1][0].value.net
		require.Zero(t, value.Cmp(d([]string{"0.02", "0.01"}[i%2])), "%s for piece %d", value, i+1)
		line.Quantity, line.Left.net, line.Left.total = kept, line.Left.net.Sub(value), line.Left.total.Sub(value)
	}
	require.True(t, line.Left.net.IsZero())
}
