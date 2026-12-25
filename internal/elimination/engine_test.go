package elimination

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Only what one company owes and the other is owed cancels out. Two debts were "eliminated"
// before, which doubled one of them.
func TestComputeElimination(t *testing.T) {
	for name, test := range map[string]struct{ source, target, want string }{
		"opposite":       {"1000", "-950.10", "950.1"},
		"the other way":  {"-0.10", "0.30", "0.1"},
		"two debts":      {"-400", "-200", "0"},
		"two claims":     {"400", "200", "0"},
		"one is settled": {"0", "-5", "0"},
	} {
		got := ComputeElimination(fx.MustDecimal(test.source), fx.MustDecimal(test.target))
		require.Zero(t, got.Eliminated.Cmp(fx.MustDecimal(test.want)), "%s: %s", name, got.Eliminated)
		lines := buildLines(got, 1, 2, 3, 4)
		require.Zero(t, lines[0].DebitDecimal.Cmp(lines[1].CreditDecimal), name)
		require.Zero(t, lines[0].CreditDecimal.Cmp(lines[1].DebitDecimal), name)
	}
}

func TestSummariesOfEarlierReleasesAreRead(t *testing.T) {
	var summary SimulationSummary
	require.NoError(t, json.Unmarshal([]byte(`{"source_balance":1000.5,"target_balance":-950,"eliminated":950}`), &summary))
	require.Zero(t, summary.Eliminated.Cmp(fx.MustDecimal("950")))
	text, err := json.Marshal(summary)
	require.NoError(t, err)
	require.JSONEq(t, `{"source_balance":1000.5,"target_balance":-950,"eliminated":950}`, string(text))
}
