//go:build integration

package migrations

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestTimesBeforeAndAfter000207: what was stored in UTC without saying so is the same moment afterwards, on whatever
// connection it is read. And no column without a zone is left.
func TestTimesBeforeAndAfter000207(t *testing.T) {
	const name = "000207_times_with_a_zone"
	tx, run := rewind(t, withoutReaders, name) // which has dropped two of its tables since
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
	var company, user, card int64
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO companies(code,name) VALUES('TZ207','x') RETURNING id`).Scan(&company))
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO users(email,password_hash) VALUES('tz207@example.test','x') RETURNING id`).Scan(&user))
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO rate_cards(company_id,origin_city,origin_country,destination_city,destination_country,service_level,base_rate,currency,effective_date,is_active,created_by,created_at,updated_at)
		VALUES($1,'a','ID','b','ID','STANDARD',1,'IDR','2026-11-30',TRUE,$2,'2026-11-30 18:30','2026-11-30 18:30') RETURNING id`, company, user).Scan(&card))
	exec(`SET LOCAL timezone='Asia/Jakarta'`)
	moment := func() string {
		var at time.Time
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT created_at FROM rate_cards WHERE id=$1`, pgx.QueryExecModeExec, card).Scan(&at))
		return at.UTC().Format(time.DateTime)
	}
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "2026-11-30 18:30:00", moment())
	var left int
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT COUNT(*) FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema,table_name) WHERE c.table_schema='public' AND t.table_type='BASE TABLE' AND c.data_type='timestamp without time zone'`).Scan(&left))
	require.Zero(t, left, "a time says which moment it means")
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "2026-11-30 18:30:00", moment(), "as the release before reads it")
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "2026-11-30 18:30:00", moment())
}
