package ap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func orderFact(line, product int64, price, tax, ordered, received, billed string) OrderFact {
	d := fx.MustDecimal
	return OrderFact{POLineID: line, ProductID: product, Price: d(price), TaxPct: d(tax), Ordered: d(ordered), Received: d(received), Billed: d(billed), LineOrdered: d(ordered), LineBilled: d(billed)}
}

// TestMatchComparesWithWhatArrived: ten were ordered at 100 with 11% tax.
func TestMatchComparesWithWhatArrived(t *testing.T) {
	line := func(quantity, price, tax float64) APInvoiceLine {
		id := int64(200)
		return APInvoiceLine{ID: 1, POLineID: &id, ProductID: 7, Quantity: quantity, UnitPrice: price, TaxPct: tax}
	}
	exact := MatchingPolicy{ID: 3, RequireReceipt: true, AutoPost: true}
	loose := MatchingPolicy{ID: 3, RequireReceipt: true, QtyTolerancePct: 10, PriceTolerancePct: 5, TaxTolerancePct: 1, TotalToleranceAmt: 100}
	service := orderFact(200, 7, "100", "11", "10", "0", "0")
	service.Service = true
	all := orderFact(200, 7, "100", "11", "10", "10", "0")
	for name, test := range map[string]struct {
		policy  MatchingPolicy
		fact    OrderFact
		line    APInvoiceLine
		total   float64
		want    string
		reasons []string // of the line, then of the invoice
	}{
		"all of it":                          {exact, all, line(10, 100, 11), 1110, MatchExact, nil},
		"a part of it":                       {exact, all, line(2.5, 100, 11), 277.5, MatchExact, nil},
		"nothing has come":                   {exact, orderFact(200, 7, "100", "11", "10", "0", "0"), line(1, 100, 11), 111, MatchException, []string{reasonNotReceived}},
		"not all has come":                   {exact, orderFact(200, 7, "100", "11", "10", "4", "0"), line(5, 100, 11), 555, MatchException, []string{reasonNotReceived}},
		"all has come but some was billed":   {exact, orderFact(200, 7, "100", "11", "10", "10", "8"), line(3, 100, 11), 333, MatchException, []string{reasonOverOrdered, reasonNotReceived}},
		"the rest":                           {exact, orderFact(200, 7, "100", "11", "10", "10", "8"), line(2, 100, 11), 222, MatchExact, nil},
		"more came than was ordered":         {exact, orderFact(200, 7, "100", "11", "10", "12", "0"), line(12, 100, 11), 1332, MatchException, []string{reasonOverOrdered}},
		"a service never comes":              {exact, service, line(10, 100, 11), 1110, MatchExact, nil},
		"the receipt does not matter":        {MatchingPolicy{ID: 3}, orderFact(200, 7, "100", "11", "10", "0", "0"), line(10, 100, 11), 1110, MatchExact, nil},
		"a cent dearer":                      {exact, all, line(10, 100.01, 11), 1110.11, MatchException, []string{reasonPrice, reasonTotal}},
		"cheaper is a difference too":        {exact, all, line(10, 99, 11), 1098.9, MatchException, []string{reasonPrice, reasonTotal}},
		"another tax rate":                   {exact, all, line(10, 100, 12), 1120, MatchException, []string{reasonTax, reasonTotal}},
		"a total that its lines do not give": {exact, all, line(10, 100, 11), 1111, MatchException, []string{reasonTotal}},
		"within every tolerance":             {loose, orderFact(200, 7, "100", "11", "10", "10", "0"), line(11, 105, 12), 1293.6, MatchTolerated, nil},
		"tolerated, but too much money":      {loose, orderFact(200, 7, "1000", "0", "10", "10", "0"), line(10, 1020, 0), 10200, MatchException, []string{reasonTotal}},
		"above the tolerance":                {loose, all, line(11.01, 100, 11), 1222.11, MatchException, []string{reasonOverOrdered, reasonNotReceived}},
		"a tolerance of nothing is nothing":  {loose, orderFact(200, 7, "100", "11", "10", "0", "0"), line(1, 100, 11), 111, MatchException, []string{reasonNotReceived}},
		"another product":                    {exact, orderFact(200, 8, "100", "11", "10", "10", "0"), line(10, 100, 11), 1110, MatchException, []string{reasonOtherProduct, reasonTotal}},
		"nothing billed":                     {exact, all, line(0, 100, 11), 0, MatchException, []string{reasonNoLines}},
		"less than nothing":                  {exact, all, line(-1, 100, 11), -111, MatchException, []string{reasonBadQuantities, reasonTotal}},
		"an order without a price":           {exact, orderFact(200, 7, "0", "0", "10", "10", "0"), line(10, 0, 0), 0, MatchException, []string{reasonNoPrice}},
	} {
		t.Run(name, func(t *testing.T) {
			run, err := match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1, Total: test.total}, Lines: []APInvoiceLine{test.line}}, test.policy, map[int64]OrderFact{200: test.fact}, nil)
			require.NoError(t, err)
			require.Equal(t, test.want, run.Status)
			require.Equal(t, test.reasons, append(run.Lines[0].Reasons, run.Reasons...))
			action := map[bool]string{true: "AUTO_POST", false: "MANUAL_POST"}[test.policy.AutoPost]
			if test.want == MatchException {
				action = "REVIEW_REQUIRED"
			}
			require.Equal(t, action, run.ActionRecommended)
			for _, reason := range append(run.Lines[0].Reasons, run.Reasons...) {
				require.NotEqual(t, reason, ReasonLabel(reason), "it has words")
			}
		})
	}
}

// onLines makes the facts of two lines of one product: what each has of the whole.
func onLines(prices, ordered, billed [2]string, received string) map[int64]OrderFact {
	d := fx.MustDecimal
	facts := map[int64]OrderFact{}
	for i := range 2 {
		facts[int64(i+1)] = OrderFact{POLineID: int64(i + 1), ProductID: 7, Price: d(prices[i]), TaxPct: d("0"), Received: d(received),
			Ordered: d(ordered[0]).Add(d(ordered[1])), Billed: d(billed[0]).Add(d(billed[1])), LineOrdered: d(ordered[i]), LineBilled: d(billed[i])}
	}
	return facts
}

// TestMatchAddsUpTheProduct: it is on two lines of the order, at two prices.
func TestMatchAddsUpTheProduct(t *testing.T) {
	first, second := int64(1), int64(2)
	policy := MatchingPolicy{RequireReceipt: true}
	compare := func(a, priceA, b, priceB float64, facts map[int64]OrderFact) MatchingRun {
		run, err := match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1, Total: a*priceA + b*priceB}, Lines: []APInvoiceLine{
			{ID: 1, POLineID: &first, ProductID: 7, Quantity: a, UnitPrice: priceA}, {ID: 2, POLineID: &second, ProductID: 7, Quantity: b, UnitPrice: priceB}}}, policy, facts, nil)
		require.NoError(t, err)
		return run
	}
	facts := onLines([2]string{"10", "12"}, [2]string{"8", "8"}, [2]string{"0", "0"}, "6")
	require.Equal(t, MatchExact, compare(5, 10, 1, 12, facts).Status)
	run := compare(5, 10, 2, 12, facts)
	require.Equal(t, MatchException, run.Status)
	require.Equal(t, []string{reasonNotReceived}, run.Lines[0].Reasons, "neither line alone is too much")
	require.Equal(t, []string{reasonNotReceived}, run.Lines[1].Reasons)
	require.Equal(t, MatchExact, compare(0, 10, 6, 12, facts).Status, "a line that is not billed this time")
	require.Equal(t, []string{reasonNoLines}, compare(0, 10, 0, 12, facts).Reasons)

	// One at a million and 99 at ten, billed the other way round.
	facts = onLines([2]string{"1000000", "10"}, [2]string{"1", "99"}, [2]string{"0", "0"}, "100")
	require.Equal(t, MatchExact, compare(1, 1000000, 99, 10, facts).Status)
	run = compare(99, 1000000, 1, 10, facts)
	require.Equal(t, MatchException, run.Status)
	require.Equal(t, []string{reasonOverOrdered}, run.Lines[0].Reasons)
	facts = onLines([2]string{"1000000", "10"}, [2]string{"1", "99"}, [2]string{"1", "0"}, "100")
	require.Equal(t, MatchException, compare(1, 1000000, 0, 10, facts).Status, "the dear one was billed before")

	// Ten, and one free: the second line has no price because it costs nothing.
	facts = onLines([2]string{"10", "0"}, [2]string{"10", "1"}, [2]string{"0", "0"}, "11")
	require.Equal(t, MatchExact, compare(10, 10, 1, 0, facts).Status)
	require.Contains(t, compare(10, 10, 1, 5, facts).Lines[1].Reasons, reasonNoPrice, "but it is billed")
	facts = onLines([2]string{"0", "0"}, [2]string{"10", "1"}, [2]string{"0", "0"}, "11")
	require.Equal(t, []string{reasonNoPrice}, compare(10, 0, 1, 0, facts).Lines[0].Reasons, "nobody has entered a price")

	empty, err := match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1}}, policy, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{reasonNoLines}, empty.Reasons)
}

func TestLeftToBill(t *testing.T) {
	lines := []procurement.POLine{{ID: 1, ProductID: 7, Qty: 5}, {ID: 2, ProductID: 7, Qty: 5}, {ID: 3, ProductID: 8, Qty: 2, Note: "Blue"}}
	facts := func(received string, billed [2]string) map[int64]OrderFact {
		facts := onLines([2]string{"2000", "1000"}, [2]string{"5", "5"}, billed, received)
		facts[3] = orderFact(3, 8, "1", "0", "2", "0", "2")
		return facts
	}
	quantities := func(billed []CreateAPInvoiceLineInput) map[int64]float64 {
		left := map[int64]float64{}
		for _, line := range billed {
			left[*line.POLineID] += line.Quantity
			require.Equal(t, map[int64]float64{1: 2000, 2: 1000}[*line.POLineID], line.UnitPrice)
		}
		return left
	}
	for name, test := range map[string]struct {
		received string
		billed   [2]string
		want     map[int64]float64
	}{
		"the bill came first; the blue ones are billed": {"0", [2]string{"0", "0"}, map[int64]float64{1: 5, 2: 5}},
		"some of the second line":                       {"6.5", [2]string{"0", "0"}, map[int64]float64{1: 5, 2: 1.5}},
		"the first line is billed":                      {"6.5", [2]string{"5", "0"}, map[int64]float64{2: 1.5}},
		"two more came than were ordered":               {"12", [2]string{"0", "0"}, map[int64]float64{1: 5, 2: 7}},
		"nothing is left":                               {"6", [2]string{"5", "1"}, map[int64]float64{}},
	} {
		require.Equal(t, test.want, quantities(leftToBill(lines, facts(test.received, test.billed))), name)
	}

	// Two receipts of five: the second one is about the second line.
	for i, billed := range [][2]string{{"0", "0"}, {"5", "0"}} {
		bill, err := billReceipt([]procurement.GRNLine{{ID: 9, ProductID: 7, Qty: 5}}, lines, facts("5", billed))
		require.NoError(t, err)
		require.Equal(t, map[int64]float64{int64(i + 1): 5}, quantities(bill))
		require.EqualValues(t, 9, *bill[0].GRNLineID)
	}
	// One receipt of eight is on both.
	bill, err := billReceipt([]procurement.GRNLine{{ID: 9, ProductID: 7, Qty: 8}}, lines, facts("8", [2]string{"0", "0"}))
	require.NoError(t, err)
	require.Equal(t, map[int64]float64{1: 5, 2: 3}, quantities(bill))
	_, err = billReceipt([]procurement.GRNLine{{ID: 9, ProductID: 99, Qty: 8}}, lines, nil)
	require.ErrorIs(t, err, ErrGRNLineHasNoPOLine)
}

// TestAPartOfACartonMayBeACentOff: a dozen costs 0.18, so a piece is 0.015. Its bill has either cent, whatever was billed
// or voided since it was written, and no other amount.
func TestAPartOfACartonMayBeACentOff(t *testing.T) {
	fact := orderFact(200, 7, "0.015", "0", "12", "12", "1")
	fact.Unit = units.Unit{ID: 1, Name: "CTN", Num: 12, Den: 1}
	fact.UnitPrice, fact.LineValue, fact.LineBilledNet = fx.MustDecimal("0.18"), fx.MustDecimal("0.18"), fx.MustDecimal("0.02")
	order := int64(200)
	for amount, want := range map[float64]string{0: MatchException, 0.01: MatchExact, 0.02: MatchExact, 0.03: MatchException} {
		line := APInvoiceLine{ID: 1, POLineID: &order, ProductID: 7, Quantity: 1, UnitPrice: 0.015, Subtotal: amount}
		run, err := match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1, Total: amount}, Lines: []APInvoiceLine{line}}, MatchingPolicy{ID: 3, RequireReceipt: true}, map[int64]OrderFact{200: fact}, nil)
		require.NoError(t, err)
		require.Equal(t, want, run.Status, "%v", amount)
	}
}
