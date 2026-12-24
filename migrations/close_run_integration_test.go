//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOneOpenCloseRunRefusesToGuess(t *testing.T) {
	const name = "000150_one_open_close_run"
	ctx := context.Background()
	prepare := func(t *testing.T, statuses ...string) (func(string, ...any) error, func(string) error) {
		tx, run := rewind(t, name)
		exec := func(query string, args ...any) error { _, err := tx.Exec(ctx, query, args...); return err }
		require.NoError(t, exec(`INSERT INTO companies(code,name) VALUES('RUN150','x')`))
		require.NoError(t, exec(`INSERT INTO users(email,password_hash) VALUES('run150@example.test','x')`))
		require.NoError(t, exec(`INSERT INTO periods(code,start_date,end_date) VALUES('RUN150','2087-01-01','2087-01-31')`))
		require.NoError(t, exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) SELECT p.id,c.id,'x',p.start_date,p.end_date FROM periods p, companies c WHERE p.code='RUN150' AND c.code='RUN150'`))
		for _, status := range statuses {
			require.NoError(t, exec(`INSERT INTO period_close_runs(company_id,period_id,status,created_by) SELECT c.id,a.id,$1::period_close_run_status,u.id FROM companies c JOIN accounting_periods a ON a.company_id=c.id JOIN users u ON u.email='run150@example.test' WHERE c.code='RUN150'`, status))
		}
		return exec, run
	}
	t.Run("history and one open run", func(t *testing.T) {
		exec, run := prepare(t, "COMPLETED", "CANCELLED", "COMPLETED", "IN_PROGRESS")
		require.NoError(t, run(name+".up.sql"))
		require.ErrorContains(t, exec(`INSERT INTO period_close_runs(company_id,period_id,status,created_by) SELECT company_id,period_id,'DRAFT',created_by FROM period_close_runs WHERE status='IN_PROGRESS' AND company_id=(SELECT id FROM companies WHERE code='RUN150')`), "uq_period_close_runs_open")
	})
	t.Run("two open runs", func(t *testing.T) {
		_, run := prepare(t, "DRAFT", "IN_PROGRESS")
		require.ErrorContains(t, run(name+".up.sql"), "more than one open close run")
	})
}
