package fx

import (
	"math"
	"testing"
)

// TestAmountsAreCalculatedAsDecimals: halves of a cent are kept, which float64 loses.
func TestAmountsAreCalculatedAsDecimals(t *testing.T) {
	for _, tt := range []struct{ got, want float64 }{
		{RoundFloat(1.005, 2), 1.01},
		{RoundFloat(-1.005, 2), -1.01},
		{RoundFloat(0.1+0.2, 2), 0.3},
		{RoundFloat(99999999999.995, 2), 100000000000},
		{Product(1.1, 1.05, 2), 1.16}, // 1.155
		{Product(3, 0.335, 2), 1.01},
		{Prorate(100, 1, 3, 2), 33.33},
		{Prorate(0.05, 1, 2, 2), 0.03},
	} {
		if tt.got != tt.want {
			t.Errorf("got %v, want %v", tt.got, tt.want)
		}
	}
	for _, got := range []float64{RoundFloat(math.NaN(), 2), Product(math.Inf(1), 1, 2), Prorate(1, 1, 0, 2)} {
		if !math.IsNaN(got) {
			t.Errorf("got %v for what is no number", got)
		}
	}
}
