package shared

import (
	"math"
	"testing"
)

func TestCalculateLineTotals(t *testing.T) {
	cases := []struct {
		name                                  string
		qty, price, discPct, taxPct           float64
		wantNet, wantDisc, wantTax, wantTotal float64
	}{
		{"plain", 4, 25, 10, 11, 90, 10, 9.9, 99.9},
		{"zero discount and tax", 2, 12.5, 0, 0, 25, 0, 0, 25},
		{"3 x 0.10 with 11% tax", 3, 0.10, 0, 11, 0.30, 0, 0.03, 0.33},
		{"1.005 discount rounds half-up", 1, 20.10, 5, 0, 19.09, 1.01, 0, 19.09},
		{"0.015 rounds to 0.02", 1, 0.015, 0, 0, 0.02, 0, 0, 0.02},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disc, tax, total, net := CalculateLineTotals(tc.qty, tc.price, tc.discPct, tc.taxPct)
			if disc != tc.wantDisc || tax != tc.wantTax || total != tc.wantTotal || net != tc.wantNet {
				t.Fatalf("got disc=%v tax=%v total=%v net=%v; want disc=%v tax=%v total=%v net=%v",
					disc, tax, total, net, tc.wantDisc, tc.wantTax, tc.wantTotal, tc.wantNet)
			}
		})
	}
}

func TestRound2HalfUpOnBinaryFloats(t *testing.T) {
	cases := map[float64]float64{1.005: 1.01, 0.015: 0.02, 2.675: 2.68, 1.004: 1, 0: 0, -1.005: -1.01}
	for in, want := range cases {
		if got := Round2(in); got != want {
			t.Errorf("Round2(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestSumMoneyEqualsSumOfRoundedLines(t *testing.T) {
	var totals, taxes, nets []float64
	for i := 0; i < 50; i++ {
		_, tax, total, net := CalculateLineTotals(float64(i%7+1), 0.37+float64(i)*0.013, 3.5, 7.25)
		totals, taxes, nets = append(totals, total), append(taxes, tax), append(nets, net)
	}
	subtotal, tax, total := SumMoney(nets), SumMoney(taxes), SumMoney(totals)
	if want := SumMoney(totals); total != want {
		t.Fatalf("total %v != sum of line totals %v", total, want)
	}
	if got := Round2(subtotal + tax); got != total {
		t.Fatalf("subtotal+tax = %v, total = %v", got, total)
	}
	for _, v := range append(append(totals, taxes...), nets...) {
		if Round2(v) != v {
			t.Fatalf("value %v has more than 2 decimals", v)
		}
	}
}

func TestCheckAmountsRefuseWhatNumeric18_2CannotHold(t *testing.T) {
	// 100 x 999999999999999: both inputs fit their columns, the line does not.
	discount, tax, total, net := CalculateLineTotals(100, 999999999999999, 0, 0)
	if err := CheckLineAmounts(3, discount, tax, total, net); err == nil || err.Error() != "lines[2]: amount is too large" {
		t.Fatalf("err = %v", err)
	}
	discount, tax, total, net = CalculateLineTotals(1, 999999999999999, 0, 0)
	if err := CheckLineAmounts(1, discount, tax, total, net); err != nil {
		t.Fatalf("a line that fits was refused: %v", err)
	}
	// The line total fits but tax pushes it over.
	discount, tax, total, net = CalculateLineTotals(1, 999999999999999, 0, 100000)
	if err := CheckLineAmounts(1, discount, tax, total, net); err == nil {
		t.Fatal("tax overflow accepted")
	}
	if err := CheckLineAmounts(1, 0, 0, math.NaN(), 0); err == nil {
		t.Fatal("NaN accepted")
	}

	for name, h := range map[string][3]float64{
		"subtotal":     {1e16, 0, 0},
		"tax_amount":   {0, 1e16, 0},
		"total_amount": {0, 0, 1e16},
	} {
		if err := CheckHeaderAmounts(h[0], h[1], h[2]); err == nil || err.Error() != name+": is too large" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := CheckHeaderAmounts(9999999999999998, 1, 9999999999999998); err != nil {
		t.Fatalf("header that fits was refused: %v", err)
	}
}
