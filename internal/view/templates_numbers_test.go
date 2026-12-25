package view

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAmountsWithATypeOfTheirOwn: an amount in rupiah is an int64 with a name. It must not be shown
// as zero.
func TestAmountsWithATypeOfTheirOwn(t *testing.T) {
	type rupiah int64
	type rate float64
	require.InDelta(t, 8500000, numberOf(rupiah(8500000)), 0)
	require.InDelta(t, 0.5, numberOf(rate(0.5)), 0)
	limit := rupiah(60000000)
	require.InDelta(t, 60000000, numberOf(&limit), 0)
	require.Zero(t, numberOf((*rupiah)(nil)))
	require.Zero(t, numberOf(nil))
	require.Zero(t, numberOf(struct{}{}))
}
