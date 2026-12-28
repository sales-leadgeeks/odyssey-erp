package opening

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// TestALargeAmountTakesSeveralLines: a line of the ledger holds twelve digits, and all accounts of a part can be more.
func TestALargeAmountTakesSeveralLines(t *testing.T) {
	for text, want := range map[string]int{"5": 1, "999999999999.99": 1, "1000000000000": 2, "2500000000000.01": 3, "-2500000000000.01": 3, "-7": 1} {
		amount := fx.MustDecimal(text)
		lines := linesOf(1, amount)
		require.Len(t, lines, want, text)
		var sum fx.Decimal
		for _, line := range lines {
			require.LessOrEqual(t, line.DebitDecimal.Cmp(largest), 0)
			require.LessOrEqual(t, line.CreditDecimal.Cmp(largest), 0)
			sum = sum.Add(line.DebitDecimal).Sub(line.CreditDecimal)
		}
		require.Zero(t, sum.Cmp(amount), text)
	}
}
