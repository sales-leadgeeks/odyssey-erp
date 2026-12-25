package banks

import (
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestStatementAmountsAsBanksWriteThem(t *testing.T) {
	amount := func(text string) (float64, error) {
		exact, err := StatementAmount(text)
		if err != nil {
			return 0, err
		}
		return shared.ParseAmount(exact)
	}
	for text, want := range map[string]float64{
		"1000": 1000, "-1000.50": -1000.5, "+1000.00": 1000, ".50": 0.5, "100.": 100, "1,000,000.25": 1000000.25, "1,000": 1000,
		"1.000.000": 1000000, "-1.250,75": -1250.75, "1.000.000,5": 1000000.5, "12,5": 12.5, "0.125": 0.125, "1 500 000": 1500000,
	} {
		if got, err := amount(text); err != nil || got != want {
			t.Errorf("StatementAmount(%q) = %v, %v, want %v", text, got, err, want)
		}
	}
	for _, text := range []string{"", "1.000", "-25.500", "NaN", "Inf", "abc", "1,00,000", "1.00.000", "1e9", "+-500", "--500", "-", "+"} {
		if got, err := amount(text); err == nil {
			t.Errorf("StatementAmount(%q) = %v, want an error", text, got)
		}
	}
}
