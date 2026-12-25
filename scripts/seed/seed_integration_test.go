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
	content := func() map[string]string {
		sums := map[string]string{}
		for _, table := range tables {
			var sum string
			name := pgx.Identifier{table}.Sanitize()
			require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT COUNT(*)||' '||COALESCE(MD5(STRING_AGG(MD5(%[1]s::text),'' ORDER BY MD5(%[1]s::text))),'') FROM %[1]s`, name)).Scan(&sum))
			sums[table] = sum
		}
		return sums
	}
	before := content()
	require.NotEqual(t, "0 ", before["journal_lines"])
	require.NoError(t, seedAll(t.Context(), pool))
	require.Equal(t, before, content())

	// A newer release brings permissions; the administrator of the demo gets them.
	_, err = pool.Exec(t.Context(), `DELETE FROM permissions WHERE name='procurement.rfq.view'`)
	require.NoError(t, err)
	require.NoError(t, seedAll(t.Context(), pool))
	var holders string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT STRING_AGG(r.name,',') FROM role_permissions g JOIN roles r ON r.id=g.role_id JOIN permissions p ON p.id=g.permission_id WHERE p.name='procurement.rfq.view'`).Scan(&holders))
	require.Equal(t, "admin", holders)
}
