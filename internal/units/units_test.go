package units

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestQuantitiesComeOutOrAreRefused(t *testing.T) {
	carton, third, roll := Unit{1, "CTN", 12, 1}, Unit{2, "PACK", 1, 3}, Unit{3, "ROLL", 125, 1000}
	for _, one := range []struct {
		unit     Unit
		quantity float64
		base     float64
		says     string
	}{
		{carton, 1000, 12000, ""},
		{carton, 0.5, 6, ""},
		{carton, 0.0001, 0.0012, ""},
		{third, 3, 1, ""},
		{third, 1, 0, "the nearest are 0.9999 PACK (0.3333 KG) or 1.0002 PACK (0.3334 KG)"},
		{third, 0.0001, 0, "the nearest is 0.0003 PACK (0.0001 KG)"},
		{roll, 0.0008, 0.0001, ""},
		{roll, 0.0009, 0, "the nearest are 0.0008 ROLL (0.0001 KG) or 0.0016 ROLL (0.0002 KG)"},
		{Unit{}, 1.23456, 0, "the nearest are 1.2345 KG or 1.2346 KG"},
		{Unit{}, 1.2345, 1.2345, ""},
	} {
		base, err := one.unit.ToBase(one.quantity, "KG")
		if one.says != "" {
			require.ErrorContains(t, err, one.says)
			require.Contains(t, shared.UserMessage(err), "Jumlah ini tidak pas dalam KG")
			continue
		}
		require.NoError(t, err)
		require.InDelta(t, one.base, base, 0)
		back, ok := one.unit.FromBase(base)
		require.True(t, ok)
		require.InDelta(t, one.quantity, back, 0)
	}
	_, ok := carton.FromBase(1)
	require.False(t, ok, "a twelfth")
	require.Equal(t, "12 PCS", carton.Factor("PCS"))
	require.Equal(t, "1/3 KG", third.Factor("KG"))
	require.Equal(t, "0.125 KG", roll.Factor("KG"))
}

func TestPricesAreRoundedOnce(t *testing.T) {
	carton, half := Unit{1, "CTN", 12, 1}, Unit{2, "BOX", 6, 1}
	require.Equal(t, "8.3333000000", Unit{}.PriceFrom(carton, fx.MustDecimal("100"), 4).String())
	require.Equal(t, "50.0000000000", half.PriceFrom(carton, fx.MustDecimal("100"), 2).String(), "and not twice")
	base, price, written, err := carton.Write(1000, 100, "PCS", 4)
	require.NoError(t, err)
	require.InDelta(t, 12000, base, 0)
	require.InDelta(t, 8.3333, price, 0)
	require.Equal(t, "100000.0000000000", written.Value(base, price).String())
	_, _, _, err = carton.Write(1e9, 1, "PCS", 4)
	require.ErrorContains(t, err, "too large")
}

func TestThePartsAreTheWhole(t *testing.T) {
	d := fx.MustDecimal
	for _, c := range []struct {
		value, whole string
		each, atMost string // a part is never more than a cent away from the others
	}{{"100", "3", "33.33", "33.34"}, {"0.18", "12", "0.01", "0.02"}, {"0.06", "12", "0", "0.01"}, {"100", "144", "0.69", "0.70"}} {
		others, taken := d("0"), d("0")
		for others.Cmp(d(c.whole)) < 0 {
			part := Part(d(c.value), d(c.whole), others, taken, d("1"))
			require.True(t, part.Cmp(d(c.each)) >= 0 && part.Cmp(d(c.atMost)) <= 0, "%s for part %s of %s", part, others, c.value)
			others, taken = others.Add(d("1")), taken.Add(part)
		}
		require.Zero(t, taken.Cmp(d(c.value)), "%s of %s", taken, c.value)
	}
	// One that was taken back, the first of three, is made up for by whoever comes next.
	require.Equal(t, "33.3300000000", Part(d("100"), d("3"), d("2"), d("66.67"), d("1")).String())
	require.Equal(t, "0.0000000000", Part(d("0.18"), d("12"), d("11"), d("0.22"), d("1")).String(), "others have more than their part")
}
