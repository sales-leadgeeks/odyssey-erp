package shared

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseAmount(t *testing.T) {
	for raw, want := range map[string]float64{"0": 0, "12": 12, " 12.50 ": 12.5, "-3.25": -3.25, "999999999999.99": 999999999999.99} {
		got, err := ParseAmount(raw)
		require.NoError(t, err, raw)
		require.InDelta(t, want, got, 0, raw)
	}
	for _, raw := range []string{"", " ", "NaN", "nan", "Inf", "+Inf", "-Infinity", "1e5", "0x10", "1_000", "1,5", "1/2", "1.2.3", "abc", ".", "--1", "9999999999999999999999"} {
		_, err := ParseAmount(raw)
		require.ErrorIs(t, err, ErrInvalidAmount, raw)
	}
	got, err := ParseOptionalAmount("  ")
	require.NoError(t, err)
	require.Zero(t, got)
	_, err = ParseOptionalAmount("NaN")
	require.ErrorIs(t, err, ErrInvalidAmount)
}
