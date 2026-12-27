package distribution

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func at(latitude, longitude float64) spot { return spot{Latitude: &latitude, Longitude: &longitude} }

func TestNearestNext(t *testing.T) {
	for name, c := range map[string]struct {
		from   spot
		places []spot
		order  []int
		basis  string
	}{
		"along the equator":                        {at(0, 0), []spot{at(0, 2), at(0, 1.1), at(0, 0.1), at(0, 1)}, []int{2, 3, 1, 0}, RouteByDistance},
		"as near, so they stay as they are":        {at(0, 0), []spot{at(1, 0), at(-1, 0)}, []int{0, 1}, RouteByDistance},
		"degrees of longitude are shorter up":      {at(60, 0), []spot{at(61.5, 0), at(60, 2)}, []int{1, 0}, RouteByDistance},
		"one place without coordinates":            {at(0, 0), []spot{{City: "Solo"}, {Postcode: "16111"}, {Latitude: at(0, 1).Latitude, Longitude: at(0, 1).Longitude, City: "Solo"}}, []int{0, 2, 1}, RouteByArea},
		"postcodes":                                {spot{Postcode: "16110"}, []spot{{Postcode: "60111"}, {Postcode: "16820"}, {}, {Postcode: "16115"}}, []int{3, 1, 0, 2}, RouteByArea},
		"the same city, however it is written":     {spot{}, []spot{{City: "Bogor"}, {City: "Bekasi"}, {City: "BOGOR"}}, []int{0, 2, 1}, RouteByArea},
		"nothing is known":                         {at(0, 0), []spot{{}, {}}, nil, ""},
		"a warehouse that nobody has put anywhere": {spot{}, []spot{at(0, 1), at(0, 2)}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			order, basis := nearestNext(c.from, c.places)
			require.Equal(t, c.order, order)
			require.Equal(t, c.basis, basis)
		})
	}
	require.InDelta(t, 111.19, kilometres(at(0, 0), at(0, 1)), 0.01)
}

func TestCoordinatesAndPostcodes(t *testing.T) {
	latitude, longitude, err := coordinatesOf(" -6.5950381, 106.816635 ")
	require.NoError(t, err)
	require.Equal(t, []float64{-6.595038, 106.816635}, []float64{latitude.Float64(), longitude.Float64()})
	for _, wrong := range []string{"-6.5", "6,5, 106,8", "91, 0", "0, 180.1", "Bogor, Bekasi", "1 2 3"} {
		_, _, err := coordinatesOf(wrong)
		require.ErrorIs(t, err, errCoordinates, wrong)
	}
	require.Equal(t, "16111", postcodeOf("Jl. Raya 10250 No. 5, Bogor 16111"))
	require.Empty(t, postcodeOf("Jl. Raya No. 123456, Bogor"))
}
