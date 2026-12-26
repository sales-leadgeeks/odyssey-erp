//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPlanningTimetableBeforeAndAfter: runs of before say nothing about what was new in them, and no company is planned by
// itself.
func TestPlanningTimetableBeforeAndAfter(t *testing.T) {
	const name = "000242_planning_timetable"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	at := fmt.Sprint(time.Now().UnixNano())
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "PT"+at)
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, at+"@example.test")
	before := id(`INSERT INTO mrp_planning_runs(company_id,as_of_date,input_snapshot,created_by) VALUES($1,CURRENT_DATE,'{}',$2) RETURNING id`, company, user)
	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM mrp_planning_runs WHERE id=$1 AND scheduled_for IS NULL AND new_orders IS NULL AND new_findings IS NULL`, before))
	require.Zero(t, id(`SELECT COUNT(*) FROM mrp_planning_timetables`))
	for _, days := range []string{"{}", "{7}", "{-1,2}"} {
		_, err := tx.Exec(ctx, `SAVEPOINT before`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO mrp_planning_timetables(company_id,weekdays,runs_at,updated_by) VALUES($1,$2::int[],'05:30',$3)`, company, days, user)
		require.ErrorContains(t, err, "weekdays", days)
		_, err = tx.Exec(ctx, `ROLLBACK TO before`)
		require.NoError(t, err)
	}
	require.Equal(t, company, id(`INSERT INTO mrp_planning_timetables(company_id,weekdays,runs_at,updated_by) VALUES($1,'{1,5}','05:30',$2) RETURNING company_id`, company, user))
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM mrp_planning_runs WHERE id=$1`, before))
}
