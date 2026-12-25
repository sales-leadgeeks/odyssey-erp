//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClockTimesAreCorrected: what was typed by hand moves to the moment that was meant, files stay for
// people to look at, and the way back restores everything.
func TestClockTimesAreCorrected(t *testing.T) {
	const name = "000199_local_clock_times"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	company := id(`INSERT INTO companies(code,name) VALUES('CLK199','x') RETURNING id`)
	person := func(number string) int64 {
		return id(`INSERT INTO hr_employees(company_id,employee_number,name,email,hire_date) VALUES($1,$2,$2,$2,'2020-01-01') RETURNING id`, company, number)
	}
	record := func(employee int64, source string, in, out any) {
		t.Helper()
		_, err := tx.Exec(ctx, `INSERT INTO hr_attendance(employee_id,attendance_date,check_in,check_out,source) VALUES($1,'2026-09-18',$2,$3,$4)`, employee, in, out, source)
		require.NoError(t, err)
	}
	hand, half, file, absent := person("CLK-1"), person("CLK-2"), person("CLK-3"), person("CLK-4")
	record(hand, "MANUAL", "2026-09-18 08:30+00", "2026-09-18 17:30+00")
	record(half, "MANUAL", "2026-09-18 08:30+00", nil)
	record(file, "CSV", "2026-09-18 08:30+07", "2026-09-18 17:30+07")
	record(absent, "MANUAL", nil, nil)
	users := [2]int64{id(`INSERT INTO users(email,password_hash) VALUES('clk1@example.test','x') RETURNING id`), id(`INSERT INTO users(email,password_hash) VALUES('clk2@example.test','x') RETURNING id`)}
	delegation := func(from, to string) int64 {
		return id(`INSERT INTO approval_delegations(delegator_id,delegate_id,starts_at,ends_at) VALUES($1,$2,$3,$4) RETURNING id`, users[0], users[1], from, to)
	}
	long := delegation("2026-09-18 02:00+00", "2026-09-20 23:59:59.999999+00")
	short := delegation("2026-09-18 18:00+00", "2026-09-18 23:59:59.999999+00") // made after 17:00 UTC
	shown := func() (text string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT STRING_AGG(COALESCE(TO_CHAR(check_in AT TIME ZONE 'UTC','HH24:MI'),'-')||' '||COALESCE(TO_CHAR(check_out AT TIME ZONE 'UTC','HH24:MI'),'-'),', ' ORDER BY employee_id) FROM hr_attendance WHERE employee_id=ANY($1)`, []int64{hand, half, file, absent}).Scan(&text))
		return text
	}
	ends := func(delegation int64) (text string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT TO_CHAR(ends_at AT TIME ZONE 'UTC','DD HH24:MI') FROM approval_delegations WHERE id=$1`, delegation).Scan(&text))
		return text
	}
	before := shown()
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "01:30 10:30, 01:30 -, 01:30 10:30, - -", shown())
	require.Equal(t, "20 16:59", ends(long))
	require.Equal(t, "18 23:59", ends(short))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, before, shown())
	require.Equal(t, "20 23:59", ends(long))
	require.Equal(t, "18 23:59", ends(short))
}
