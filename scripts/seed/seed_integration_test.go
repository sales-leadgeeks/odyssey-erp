//go:build integration

package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// TestSeedingAgainChangesNothing: the database of the suite is seeded already.
func TestSeedingAgainChangesNothing(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	rows, err := pool.Query(t.Context(), `SELECT relname FROM pg_class WHERE relkind='r' AND relnamespace='public'::regnamespace`)
	require.NoError(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, tables)
	count := func() map[string]int {
		counts := map[string]int{}
		for _, table := range tables {
			var n int
			require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT COUNT(*) FROM %s`, pgx.Identifier{table}.Sanitize())).Scan(&n))
			counts[table] = n
		}
		return counts
	}
	before := count()
	require.NotZero(t, before["journal_lines"])
	require.NoError(t, seedAll(t.Context(), pool))
	require.Equal(t, before, count())
}
