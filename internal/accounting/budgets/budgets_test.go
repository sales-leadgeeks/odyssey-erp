package budgets

import (
	"slices"
	"testing"
)

func TestAYearIsSpreadToTheCent(t *testing.T) {
	for text, want := range map[string][2]string{"1200": {"100.00", "100.00"}, "1000": {"83.33", "83.37"}, "0.05": {"0.00", "0.05"}, "-100.01": {"-8.33", "-8.38"}} {
		parts, err := spreadOver(text, 12)
		if err != nil {
			t.Fatal(err)
		}
		if parts[0] != want[0] || parts[11] != want[1] {
			t.Errorf("%s = %v", text, parts)
		}
		var sum int64
		for _, part := range parts {
			value, err := cents(part)
			if err != nil {
				t.Fatal(err)
			}
			sum += value
		}
		if whole, _ := cents(text); sum != whole {
			t.Errorf("%s: the parts add up to %d", text, sum)
		}
	}
}

func TestAmountsOfABudget(t *testing.T) {
	for _, text := range []string{"", "x", "1,5", "1.234", "1e5", "NaN", "1000000000000"} {
		if _, err := cents(text); err == nil {
			t.Errorf("%q was accepted", text)
		}
	}
	for _, pair := range [][2]string{{"5", "5.00"}, {"-0.50", "-0.5"}, {"", ""}} {
		if !same(pair[0], pair[1]) {
			t.Errorf("%v differ", pair)
		}
	}
	if same("", "0") || same("1", "2") || !slices.Equal([]string{fromCents(-5), fromCents(105)}, []string{"-0.05", "1.05"}) {
		t.Error("no budget is not a budget of nothing")
	}
}
