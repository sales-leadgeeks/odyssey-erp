//go:build integration

package db

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestTheDatabaseLivesInTheBusinessDay: from midnight to seven in Jakarta, the clock of a server in UTC still shows the
// day before. Neither the program nor its connections may.
func TestTheDatabaseLivesInTheBusinessDay(t *testing.T) {
	t.Setenv("PGTZ", "UTC") // whatever the server, or somebody's environment, says
	dsn := os.Getenv("PG_DSN")
	require.NotEmpty(t, dsn)
	pool, err := New(t.Context(), dsn)
	require.NoError(t, err)
	defer pool.Close()
	sized, err := NewWithMaxConns(t.Context(), dsn, 2, 0)
	require.NoError(t, err)
	defer sized.Close()

	var day time.Time
	var hour int
	at := time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC) // half past one on the first of December
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT ($1::timestamptz)::date,EXTRACT(HOUR FROM $1::timestamptz)::int`, at).Scan(&day, &hour))
	require.Equal(t, "2026-12-01 1", day.Format(time.DateOnly)+" "+time.Duration(hour).String()[:1])
	require.NoError(t, sized.QueryRow(t.Context(), `SELECT CURRENT_DATE`).Scan(&day))
	require.Equal(t, shared.BusinessToday(), day.UTC())

	var back time.Time
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::timestamptz`, at).Scan(&back))
	require.True(t, at.Equal(back))
	require.Equal(t, "2026-12-01", back.Format(time.DateOnly), "and so does the program")
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::date`, back).Scan(&day))
	require.Equal(t, "2026-12-01", day.Format(time.DateOnly))
}
