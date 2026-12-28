package parcels

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// TestHowItGoesWithParcels: from what has happened, by its time.
func TestHowItGoesWithParcels(t *testing.T) {
	for name, tc := range map[string]struct {
		codes           []string
		pieces, arrived int // of so many that were booked
		how             string
		at              int // which of them
	}{
		"nothing":                       {nil, 0, 0, "", 0},
		"on the way":                    {[]string{"PU", "DF"}, 0, 0, Moving, 1},
		"nobody at home":                {[]string{"PU", "NH"}, 0, 0, Failed, 1},
		"tried again":                   {[]string{"NH", "WC"}, 0, 0, Moving, 1},
		"there":                         {[]string{"PU", "OK"}, 2, 2, Delivered, 1},
		"the second later":              {[]string{"PU", "OK", "WC", "OK"}, 2, 2, Delivered, 3},
		"one of two there":              {[]string{"PU", "OK"}, 2, 1, Moving, 1},
		"something is written after it": {[]string{"PU", "OK", "TP"}, 0, 0, Delivered, 1},
		"coming back":                   {[]string{"RD", "RT", "DF"}, 0, 0, Returned, 1},
		"back at the sender":            {[]string{"RT", "OK"}, 0, 0, Returned, 0},
		"a code that we do not know":    {[]string{"ZZ"}, 0, 0, Moving, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var news []sqlc.NewsOfBookingRow
			start := time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)
			for i, code := range tc.codes {
				news = append(news, sqlc.NewsOfBookingRow{Code: code, HappenedAt: stamp(start.Add(time.Duration(i) * time.Hour))})
			}
			how, at := standing(news, complete(connectors.CarrierTrack{Pieces: tc.pieces, Arrived: tc.arrived}, max(tc.pieces, 1)))
			require.Equal(t, tc.how, how)
			if how != "" {
				require.Equal(t, start.Add(time.Duration(tc.at)*time.Hour), at)
			}
		})
	}
}

// TestAllParcelsHaveToArrive, those as well of which the carrier says nothing.
func TestAllParcelsHaveToArrive(t *testing.T) {
	for _, tc := range []struct {
		booked, listed, arrived int
		all                     bool
	}{{1, 0, 0, true}, {1, 1, 0, true}, {1, 2, 1, false}, {3, 0, 0, false}, {3, 1, 1, false}, {3, 3, 1, false}, {3, 3, 3, true}, {2, 3, 2, false}} {
		require.Equal(t, tc.all, complete(connectors.CarrierTrack{Pieces: tc.listed, Arrived: tc.arrived}, tc.booked), "%+v", tc)
	}
}
