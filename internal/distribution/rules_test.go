package distribution

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestJudge(t *testing.T) {
	total := Total{Documents: 2, Items: fx.MustDecimal("12"), Weight: fx.MustDecimal("1250.5"), Volume: fx.MustDecimal("3")}
	noon := time.Date(2026, 12, 26, 12, 0, 0, 0, shared.BusinessLocation)
	van := Carriage{Vehicle: "B 1 AB", Type: "VAN", MaxWeight: "2000", MaxVolume: "2.5", OtherWeight: "800"}
	for name, c := range map[string]struct {
		by     Carriage
		rule   Rule
		text   string // of the first finding
		breaks bool
		blocks bool
		open   bool
	}{
		"a vehicle with other goods on it":           {by: van, text: "The vehicle B 1 AB carries 2.050,5 kg, at most 2.000 kg", breaks: true, blocks: true},
		"exactly at the limit":                       {rule: Rule{Kind: RuleItems, MaxItem: "12", Effect: RuleBlocks}, text: "The quantity is 12, at most 12", blocks: true},
		"more than a weight, only a warning":         {rule: Rule{Kind: RuleWeight, MaxWeight: "1250.4", Effect: RuleWarns}, text: "The weight is 1.250,5 kg, at most 1.250,4 kg", breaks: true},
		"within the hours":                           {rule: Rule{Kind: RuleWindow, From: "08:00", Until: "12:00", Effect: RuleBlocks}, text: "Leaves between 08:00 and 12:00; it is 12:00 now", blocks: true},
		"after the hours":                            {rule: Rule{Kind: RuleWindow, From: "08:00", Until: "11:59", Effect: RuleBlocks}, text: "it is 12:00 now", breaks: true, blocks: true},
		"hours over midnight, at noon":               {rule: Rule{Kind: RuleWindow, From: "22:00", Until: "04:00", Effect: RuleBlocks}, text: "it is 12:00 now", breaks: true, blocks: true},
		"a vehicle before there is one":              {rule: Rule{Kind: RuleVehicle, Vehicle: "TRUCK", Effect: RuleBlocks}, text: "has to be a truck", blocks: true, open: true},
		"a vehicle when a company carries the goods": {by: Carriage{Company: "JNE"}, rule: Rule{Kind: RuleVehicle, Vehicle: "TRUCK", Effect: RuleBlocks}, text: "has to be a truck", blocks: true},
		"an expression that nobody can judge":        {rule: Rule{Kind: RuleCustom, Effect: RuleBlocks}, text: "cannot check this rule", breaks: true, blocks: true},
	} {
		t.Run(name, func(t *testing.T) {
			var rules []Rule
			if c.rule.Kind != "" {
				rules = append(rules, c.rule)
			}
			findings := judge(total, c.by, rules, noon)
			require.NotEmpty(t, findings)
			f := findings[0]
			require.Contains(t, f.Text, c.text)
			require.Contains(t, f.Text, " / ", "both languages")
			require.Equal(t, []bool{c.breaks, c.blocks, c.open}, []bool{f.Breaks, f.Blocks, f.Open})
			require.Equal(t, c.breaks && c.blocks, f.Holds())
		})
	}
	volume := judge(total, van, nil, noon)[1]
	require.True(t, volume.Breaks && !volume.Blocks, "goods can be stacked in another way: %s", volume.Text)

	// Goods without a weight are said where a weight counts, and nowhere else.
	total.Unweighed = 3
	require.Empty(t, judge(total, Carriage{Company: "JNE"}, []Rule{{Kind: RuleItems, MaxItem: "20"}}, noon)[1:])
	unknown := judge(total, Carriage{}, []Rule{{Kind: RuleWeight, MaxWeight: "9999", Effect: RuleBlocks}}, noon)
	require.Len(t, unknown, 2)
	require.Contains(t, unknown[1].Text, "3 products have no weight yet")
	require.False(t, unknown[1].Holds())
}

func TestRulesAreSaidInWords(t *testing.T) {
	for want, rule := range map[string]Rule{
		"paling banyak 1.500 kg, paling banyak 3,5 m³, paling banyak 9 / at most 1.500 kg, at most 3,5 m³, at most 9": {Kind: "CAPACITY", MaxWeight: "1500", MaxVolume: "3.5", MaxItem: "9"}, // as an earlier release could write it
		"berangkat antara 08:00 dan 12:00 / leaves between 08:00 and 12:00":                                           {Kind: RuleWindow, From: "08:00", Until: "12:00"},
		"kendaraan sendiri adalah truk / the own vehicle is a truck":                                                  {Kind: RuleVehicle, Vehicle: "TRUCK"},
	} {
		require.Equal(t, want, rule.Asks())
	}
	require.Equal(t, 1, strings.Count(Rule{Kind: RuleCustom}.Asks(), " / "))
}
