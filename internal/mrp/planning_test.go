package mrp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var planned = time.Date(2026, time.August, 3, 0, 0, 0, 0, time.UTC) // a Monday

func in(days int) time.Time { return planned.AddDate(0, 0, days) }

func at(product int64) PlanningKey { return PlanningKey{ProductID: product, WarehouseID: 1} }

func buys(product int64, lead int) PlanningPolicy {
	return PlanningPolicy{PlanningKey: at(product), OrderType: PlanningOrderBuy, LeadDays: lead, LotSizing: LotForLot}
}

func makes(product int64, lead int) PlanningPolicy {
	return PlanningPolicy{PlanningKey: at(product), OrderType: PlanningOrderMake, LeadDays: lead, LotSizing: LotForLot}
}

func plan(t *testing.T, input PlanningInput) PlanningResult {
	t.Helper()
	input.AsOf = planned
	result, err := Plan(input)
	require.NoError(t, err)
	return result
}

func reasons(result PlanningResult) (list []string) {
	for _, issue := range result.Issues {
		list = append(list, issue.Reason)
	}
	return list
}

func TestPlanNetsSupplyAppliesSafetyStockAndLotSizing(t *testing.T) {
	asOf := time.Date(2026, time.August, 2, 14, 0, 0, 0, time.FixedZone("WIB", 7*60*60))
	result, err := Plan(PlanningInput{
		AsOf:     asOf,
		Policies: []PlanningPolicy{{PlanningKey: at(10), OrderType: PlanningOrderBuy, LeadDays: 3, SafetyStock: 2, LotSizing: LotMultiple, LotQuantity: 5}},
		Supplies: []PlanningSupply{{PlanningKey: at(10), AvailableDate: asOf, Quantity: 4, SourceRef: "ON-HAND"}},
		Demands:  []PlanningDemand{{PlanningKey: at(10), DueDate: time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC), Quantity: 10, SourceRef: "SO-100"}},
	})
	require.NoError(t, err)
	require.Len(t, result.Recommendations, 1)
	order := result.Recommendations[0]
	require.Equal(t, 10.0, order.Quantity)
	require.Equal(t, "2026-08-07", order.ReleaseDate.Format(time.DateOnly))
	require.Equal(t, "SO-100", order.DemandSourceRef)
	require.False(t, order.Late)
	require.Empty(t, result.Issues)
}

// Components are needed for what is made, not for what is on the shelf, on its way or in production.
func TestPlanAsksForTheComponentsOfWhatIsMade(t *testing.T) {
	table, leg, screw := int64(1), int64(2), int64(3)
	input := PlanningInput{
		Policies: []PlanningPolicy{makes(table, 3), makes(leg, 2), buys(screw, 0)},
		BOMs: []PlanningBOM{
			{ProductID: table, SKU: "TABLE", ScrapPct: 5, Lines: []PlanningBOMLine{{ComponentProductID: leg, Quantity: 4}, {ComponentProductID: screw, Quantity: 2, ScrapPct: 10}}},
			{ProductID: leg, SKU: "LEG", Lines: []PlanningBOMLine{{ComponentProductID: screw, Quantity: 1}}},
		},
		Demands: []PlanningDemand{{PlanningKey: at(table), DueDate: in(20), Quantity: 10, SourceRef: "SO-1"}},
		Supplies: []PlanningSupply{
			{PlanningKey: at(table), Quantity: 6, SourceRef: "ON-HAND"},
			{PlanningKey: at(leg), Quantity: 10, SourceRef: "WO-9", AvailableDate: in(5), Order: true},
		},
	}
	result := plan(t, input)
	require.Empty(t, result.Issues)
	require.Equal(t, []PlanningRecommendation{
		{PlanningKey: at(table), OrderType: PlanningOrderMake, Quantity: 4, ReleaseDate: in(17), DueDate: in(20), DemandSourceRef: "SO-1"},
		{PlanningKey: at(leg), OrderType: PlanningOrderMake, Quantity: 6.8, ReleaseDate: in(15), DueDate: in(17), DemandSourceRef: "SO-1 → TABLE"},
		{PlanningKey: at(screw), OrderType: PlanningOrderBuy, Quantity: 6.8, ReleaseDate: in(15), DueDate: in(15), DemandSourceRef: "SO-1 → TABLE → LEG"},
		{PlanningKey: at(screw), OrderType: PlanningOrderBuy, Quantity: 9.24, ReleaseDate: in(17), DueDate: in(17), DemandSourceRef: "SO-1 → TABLE"},
	}, result.Recommendations)

	input.Supplies[0].Quantity = 10
	result = plan(t, input)
	require.Empty(t, result.Recommendations)
	require.Equal(t, []string{ReasonNotNeeded}, reasons(result), "nothing is made, so nobody needs the legs of WO-9")
}

func TestPlanDoesNotStopAtOneProduct(t *testing.T) {
	result := plan(t, PlanningInput{
		Policies: []PlanningPolicy{buys(1, 4), makes(3, 1), makes(4, 1), makes(5, 1)},
		BOMs: []PlanningBOM{
			{ProductID: 4, SKU: "A", Lines: []PlanningBOMLine{{ComponentProductID: 5, Quantity: 1}}},
			{ProductID: 5, SKU: "B", Lines: []PlanningBOMLine{{ComponentProductID: 4, Quantity: 1}}},
			{ProductID: 3, SKU: "C", From: in(30), Lines: []PlanningBOMLine{{ComponentProductID: 1, Quantity: 1}}},
		},
		Demands: []PlanningDemand{
			{PlanningKey: at(1), DueDate: in(1), Quantity: 2, SourceRef: "SO-1"},
			{PlanningKey: at(2), DueDate: in(1), Quantity: 5, SourceRef: "SO-2"},
			{PlanningKey: at(3), DueDate: in(9), Quantity: 1, SourceRef: "SO-3"},
			{PlanningKey: at(4), DueDate: in(9), Quantity: 1, SourceRef: "SO-4"},
		},
		Supplies: []PlanningSupply{{PlanningKey: at(2), Quantity: 3, SourceRef: "ON-HAND"}},
	})
	require.ElementsMatch(t, []string{ReasonLateOrder, ReasonNoRule, ReasonNoRecipe, ReasonCircular}, reasons(result))
	require.Len(t, result.Recommendations, 4, "one of them for the first round of the circle")
	for _, issue := range result.Issues {
		if issue.Reason == ReasonNoRule {
			require.Equal(t, 2.0, issue.Quantity, "of the five, three are there")
		}
	}
	for _, order := range result.Recommendations {
		require.Equal(t, order.ProductID == 1, order.Late)
	}
}

// What is on its way is not bought again, however late it is.
func TestPlanUsesWhatComesLater(t *testing.T) {
	late := PlanningSupply{PlanningKey: at(1), AvailableDate: in(10), Quantity: 5, SourceRef: "PO-1", Order: true}
	need := func(quantity float64) PlanningInput {
		return PlanningInput{Policies: []PlanningPolicy{buys(1, 0)}, Supplies: []PlanningSupply{late}, Demands: []PlanningDemand{{PlanningKey: at(1), DueDate: in(4), Quantity: quantity, SourceRef: "SO-1"}}}
	}
	result := plan(t, need(5))
	require.Empty(t, result.Recommendations)
	require.Equal(t, []PlanningIssue{{PlanningKey: at(1), Reason: ReasonLateSupply, DueDate: in(4), Quantity: 5, SourceRef: "SO-1", SupplyRef: "PO-1", AvailableDate: in(10)}}, result.Issues)

	result = plan(t, need(7))
	require.Equal(t, 2.0, result.Recommendations[0].Quantity)
	require.Equal(t, []string{ReasonLateSupply}, reasons(result))

	input := need(5)
	input.Supplies = append(input.Supplies, PlanningSupply{PlanningKey: at(1), Quantity: 5, SourceRef: "ON-HAND"})
	result = plan(t, input)
	require.Empty(t, result.Recommendations)
	require.Equal(t, []string{ReasonNotNeeded}, reasons(result))

	// A safety stock may wait for what is on its way.
	input = PlanningInput{Policies: []PlanningPolicy{{PlanningKey: at(1), OrderType: PlanningOrderBuy, LeadDays: 2, SafetyStock: 5, LotSizing: LotForLot}}, Supplies: []PlanningSupply{late}}
	require.Empty(t, plan(t, input))
	input.Supplies[0].Quantity = 4
	result = plan(t, input)
	require.Equal(t, []PlanningRecommendation{{PlanningKey: at(1), OrderType: PlanningOrderBuy, Quantity: 1, ReleaseDate: in(0), DueDate: in(2), DemandSourceRef: SafetyStockRef}}, result.Recommendations)
	require.Empty(t, result.Issues)
}

func TestPlanTakesTheDemandsOfADayTogether(t *testing.T) {
	var demands []PlanningDemand
	for _, ref := range []string{"SO-1", "SO-2", "SO-3", "SO-4", "SO-5", "SO-6"} {
		demands = append(demands, PlanningDemand{PlanningKey: at(1), DueDate: in(7), Quantity: 0.1, SourceRef: ref})
	}
	result := plan(t, PlanningInput{Policies: []PlanningPolicy{buys(1, 0)}, Demands: demands})
	require.Len(t, result.Recommendations, 1)
	require.Equal(t, 0.6, result.Recommendations[0].Quantity)
	require.Equal(t, "SO-1, SO-2, SO-3, SO-4 (+2)", result.Recommendations[0].DemandSourceRef)
}

func TestPlanRefusesWhatIsNoInput(t *testing.T) {
	for name, input := range map[string]PlanningInput{
		"no day":       {},
		"rule twice":   {AsOf: planned, Policies: []PlanningPolicy{buys(1, 0), buys(1, 0)}},
		"invalid rule": {AsOf: planned, Policies: []PlanningPolicy{{PlanningKey: at(1), OrderType: PlanningOrderBuy, LotSizing: LotMinimum}}},
		"no quantity":  {AsOf: planned, Demands: []PlanningDemand{{PlanningKey: at(1), DueDate: planned}}},
	} {
		_, err := Plan(input)
		require.ErrorIs(t, err, ErrInvalidPlanningInput, name)
	}
}
