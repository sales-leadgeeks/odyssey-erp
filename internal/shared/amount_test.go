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
	for raw, want := range map[string]float64{"30000": 30000, "30.00": 30, "30.0000": 30, "0.125": 0.125, "1250.500": 1250.5, "-3.25": -3.25} {
		got, err := ParseMoney(raw)
		require.NoError(t, err, raw)
		require.InDelta(t, want, got, 0, raw)
	}
	for _, raw := range []string{"30.000", "1.250", " 999.999", "-5.000"} {
		_, err := ParseMoney(raw)
		require.ErrorIs(t, err, ErrUnclearAmount, raw)
		_, err = ParseAmount(raw)
		require.NoError(t, err, "a quantity may have three decimals")
	}
	_, err := ParseMoney("1.250.000")
	require.ErrorIs(t, err, ErrInvalidAmount)
	got, err := ParseOptionalMoney("")
	require.NoError(t, err)
	require.Zero(t, got)
	got, err = ParseOptionalAmount("  ")
	require.NoError(t, err)
	require.Zero(t, got)
	_, err = ParseOptionalAmount("NaN")
	require.ErrorIs(t, err, ErrInvalidAmount)
}
