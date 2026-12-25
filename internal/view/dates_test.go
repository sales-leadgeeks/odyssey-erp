package view

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

// TestDatesOfEveryKind: an optional date is shown like any other. A form that shows
// nothing for one clears it when it is saved.
func TestDatesOfEveryKind(t *testing.T) {
	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	noon := day.Add(12 * time.Hour)
	for _, value := range []any{day, &day, pgtype.Timestamptz{Time: day, Valid: true}, pgtype.Date{Time: day, Valid: true}} {
		require.Equal(t, "2026-03-04", formatMoment(value, time.DateOnly), "%T", value)
	}
	for _, value := range []any{nil, (*time.Time)(nil), time.Time{}, pgtype.Date{}, pgtype.Timestamptz{}, "2026-03-04"} {
		require.Empty(t, formatMoment(value, time.DateOnly), "%T", value)
	}
	require.Equal(t, "04 Mar 2026", formatDate(day))
	require.Equal(t, "04 Mar 2026 19:00", formatDate(&noon))
	require.Empty(t, formatDate((*time.Time)(nil)))
}
