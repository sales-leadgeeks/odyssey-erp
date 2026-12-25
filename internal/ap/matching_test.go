package ap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
)

func orderFact(line, product int64, price, tax, ordered, received, billed string) OrderFact {
	d := fx.MustDecimal
	return OrderFact{POLineID: line, ProductID: product, Price: d(price), TaxPct: d(tax), Ordered: d(ordered), Received: d(received), Billed: d(billed)}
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
		"nothing billed":                     {exact, all, line(0, 100, 11), 0, MatchException, []string{reasonBadQuantities}},
	} {
		t.Run(name, func(t *testing.T) {
			run, err := match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1, Total: test.total}, Lines: []APInvoiceLine{test.line}}, test.policy, map[int64]OrderFact{200: test.fact})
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

// TestMatchAddsUpTheProduct: it is on two lines of the order, at two prices.
func TestMatchAddsUpTheProduct(t *testing.T) {
	first, second := int64(1), int64(2)
	facts := map[int64]OrderFact{1: orderFact(1, 7, "10", "0", "8", "6", "0"), 2: orderFact(2, 7, "12", "0", "8", "6", "0")}
	invoice := func(a, b float64) APInvoiceWithDetails {
		return APInvoiceWithDetails{APInvoice: APInvoice{ID: 1, Total: a*10 + b*12}, Lines: []APInvoiceLine{{ID: 1, POLineID: &first, ProductID: 7, Quantity: a, UnitPrice: 10}, {ID: 2, POLineID: &second, ProductID: 7, Quantity: b, UnitPrice: 12}}}
	}
	policy := MatchingPolicy{RequireReceipt: true}
	run, err := match(invoice(5, 1), policy, facts)
	require.NoError(t, err)
	require.Equal(t, MatchExact, run.Status)
	run, err = match(invoice(5, 2), policy, facts)
	require.NoError(t, err)
	require.Equal(t, MatchException, run.Status)
	require.Equal(t, []string{reasonNotReceived}, run.Lines[0].Reasons, "neither line alone is too much")
	require.Equal(t, []string{reasonNotReceived}, run.Lines[1].Reasons)

	run, err = match(APInvoiceWithDetails{APInvoice: APInvoice{ID: 1}}, policy, nil)
	require.NoError(t, err)
	require.Equal(t, []string{reasonNoLines}, run.Reasons)
}

func TestLeftToBill(t *testing.T) {
	lines := []procurement.POLine{{ID: 1, ProductID: 7, Qty: 5}, {ID: 2, ProductID: 7, Qty: 5}, {ID: 3, ProductID: 8, Qty: 2, Note: "Blue"}}
	quantities := func(received, billed string) map[int64]float64 {
		facts := map[int64]OrderFact{1: orderFact(1, 7, "10", "11", "10", received, billed), 2: orderFact(2, 7, "12", "0", "10", received, billed), 3: orderFact(3, 8, "1", "0", "2", "0", "2")}
		left := map[int64]float64{}
		for _, line := range leftToBill(lines, facts) {
			left[*line.POLineID] = line.Quantity
			require.Equal(t, facts[*line.POLineID].Price.Float64(), line.UnitPrice)
			require.Equal(t, facts[*line.POLineID].TaxPct.Float64(), line.TaxPct)
		}
		return left
	}
	require.Equal(t, map[int64]float64{1: 5, 2: 5}, quantities("0", "0"), "the bill came first; the blue ones are billed")
	require.Equal(t, map[int64]float64{1: 5, 2: 1.5}, quantities("6.5", "0"))
	require.Equal(t, map[int64]float64{1: 1.5}, quantities("6.5", "5"))
	require.Equal(t, map[int64]float64{1: 5, 2: 7}, quantities("12", "0"), "two more came than were ordered")
	require.Empty(t, quantities("6", "6"))
}
