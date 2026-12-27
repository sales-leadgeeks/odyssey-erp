package qms

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestHowMuchIsLookedAt(t *testing.T) {
	for _, c := range []struct{ kind, number, quantity, want string }{
		{SampleAll, "", "12.5", "12.5"},
		{SampleCount, "5", "100", "5"},
		{SampleCount, "5", "3", "3"},
		{SamplePercent, "10", "100", "10"},
		{SamplePercent, "10", "25", "3"},
		{SamplePercent, "1", "24", "1"},
		{SamplePercent, "100", "7", "7"},
		{SamplePercent, "50", "0.4", "0.4"},
	} {
		got, err := sampleOf(c.kind, c.number, fx.MustDecimal(c.quantity))
		require.NoError(t, err)
		require.Zero(t, got.Cmp(fx.MustDecimal(c.want)), "%+v: %s", c, got)
	}
}

// TestTheLimitsJudge, not whoever inspects.
func TestTheLimitsJudge(t *testing.T) {
	criteria := []Criterion{
		{ID: 1, Name: "Tebal / Thick", Kind: ByMeasure, Lower: "9.5", Upper: "10.5", Unit: "mm"},
		{ID: 2, Name: "Berat", Kind: ByMeasure, Upper: "3", Optional: true},
		{ID: 3, Name: "Suhu", Kind: ByMeasure, Lower: "-2", Unit: "°C", Optional: true},
		{ID: 4, Name: "Bersih", Kind: ByQuestion},
	}
	require.Equal(t, []string{"9.5 – 10.5 mm", "≤ 3", "≥ -2 °C", "Ya / Yes"}, []string{criteria[0].Expected(), criteria[1].Expected(), criteria[2].Expected(), criteria[3].Expected()})
	for _, c := range []struct {
		thick, weight, heat, clean string
		want                       string // which conform, or a part of the refusal
	}{
		{"10", "", "", "yes", "++"},
		{"9.5; 10.5", "", "", "yes", "++"},
		{"9.5;10.51", "", "", "yes", "-+"},
		{"9.49", "3", "-2", "no", "-++-"},
		{"10", "3.0001", "-2.1", "yes", "+--+"},
		{"", "", "", "yes", "Tebal/Thick: enter its result"},
		{"10", "", "", "", "Bersih: enter its result"},
		{"10", "", "", "maybe", "answer yes or no"},
		{"10,5", "", "", "yes", "write a number"},
		{"10;", "", "", "yes", "write a number"},
		{"NaN", "", "", "yes", "write a number"},
		{strings.Repeat("9", 201), "", "", "yes", "too long"},
	} {
		results, err := judge(criteria, map[int64]Answer{1: {Value: c.thick}, 2: {Value: c.weight}, 3: {Value: c.heat}, 4: {Value: c.clean, Note: " x "}})
		if err != nil {
			require.Contains(t, shared.UserMessage(err), c.want)
			continue
		}
		got := ""
		for _, r := range results {
			got += map[bool]string{true: "+", false: "-"}[r.IsConforming]
		}
		require.Equal(t, c.want, got, "%+v", c)
	}
}

func TestAPlanSaysWhatItWants(t *testing.T) {
	good := func() PlanInput {
		return PlanInput{Name: "x", ProductID: 1, Occasion: OnReceipt, SampleKind: SampleAll, Criteria: []Criterion{{Name: "a", Kind: ByMeasure, Lower: "1", Upper: "2"}}}
	}
	in := good()
	require.NoError(t, in.check())
	for want, change := range map[string]func(*PlanInput){
		"Give this plan a name":                    func(p *PlanInput) { p.Name = " " },
		"Choose a product or a category":           func(p *PlanInput) { p.CategoryID = 2 },
		"Choose when":                              func(p *PlanInput) { p.Occasion = "" },
		"for the production of a product only":     func(p *PlanInput) { p.Step = 10 },
		"Write one to 100 criteria":                func(p *PlanInput) { p.Criteria = nil },
		"At least one criterion has to be":         func(p *PlanInput) { p.Criteria[0].Optional = true },
		"up to 100 per cent":                       func(p *PlanInput) { p.SampleKind, p.SampleNumber = SamplePercent, "101" },
		"Enter how much is looked at":              func(p *PlanInput) { p.SampleKind = SampleCount },
		"Criterion 1: enter a lower or an upper":   func(p *PlanInput) { p.Criteria[0].Lower, p.Criteria[0].Upper = "", "" },
		"Criterion 1: the lower limit is above":    func(p *PlanInput) { p.Criteria[0].Lower = "2.1" },
		"Criterion 1: limits are for what is":      func(p *PlanInput) { p.Criteria[0].Kind = ByQuestion },
		"Criterion 1: a limit has at most twelve":  func(p *PlanInput) { p.Criteria[0].Upper = "2.0000001" },
		"Criterion 1: write its name, and nothing": func(p *PlanInput) { p.Criteria[0].Name = "" },
	} {
		in := good()
		change(&in)
		err := in.check()
		require.Error(t, err, want)
		require.Contains(t, shared.UserMessage(err), want)
	}
}
