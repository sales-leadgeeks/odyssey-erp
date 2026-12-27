package sourcing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

func TestTheTotalLeavesOutWhatHasNoScore(t *testing.T) {
	for name, tc := range map[string]struct {
		weights                                    Weights
		delivery, quality, price, answers, opinion string
		want                                       string
	}{
		"all of them":                   {usualWeights, "85", "90", "88", "80", "0", "77.85"},
		"zero is a score, empty is not": {usualWeights, "0", "", "100", "", "", "36.36"},
		"nothing at all":                {usualWeights, "", "", "", "", "", ""},
		"only what counts nothing":      {Weights{Delivery: 100}, "", "70", "", "", "", ""},
		"thirds are rounded once":       {Weights{Delivery: 1, Quality: 1, Price: 98}, "33.33", "66.67", "", "", "", "50"},
	} {
		got := total(tc.weights, tc.delivery, tc.quality, tc.price, tc.answers, tc.opinion)
		require.Equal(t, tc.want, short(got), name)
	}
}

func TestFactsAddUpExactly(t *testing.T) {
	m := measure([]sqlc.SupplierFactsRow{{Kind: "DELIVERY", OrderID: 1, Good: "100.00"}, {Kind: "DELIVERY", OrderID: 2, Good: "0.00"}, {Kind: "DELIVERY", OrderID: 3, Good: "0.00"}, {Kind: "QUALITY", OrderID: 1, Good: "33.33"}, {Kind: "ANSWERS", Good: "100.00"}})
	require.Equal(t, "33.33 3, 33.33 1,  0, 100 1", short(m.delivery.score)+" 3, "+short(m.quality.score)+" 1, "+m.price.score+" 0, "+short(m.answers.score)+" 1")
	require.EqualValues(t, []int32{3, 1, 0, 1, 3}, []int32{m.delivery.count, m.quality.count, m.price.count, m.answers.count, m.orders})
}

func TestTheMonthBeforeADay(t *testing.T) {
	for day, want := range map[string]string{"2026-12-26": "2026-11-01", "2027-01-01": "2026-12-01", "2026-03-31": "2026-02-01"} {
		at, err := time.Parse(time.DateOnly, day)
		require.NoError(t, err)
		require.Equal(t, want, lastMonth(at).Format(time.DateOnly))
	}
}
