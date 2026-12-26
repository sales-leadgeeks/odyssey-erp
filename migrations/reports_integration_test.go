//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReportTablesBeforeAndAfter000268: the tables that nothing used go unless somebody has put something in them, and
// administrators may make reports.
func TestReportTablesBeforeAndAfter000268(t *testing.T) {
	const name = "000268_reports"
	tx, run := rewind(t, name)
	ctx := t.Context()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	company := id(`INSERT INTO companies(code,name) VALUES('RP268','x') RETURNING id`)
	admin := id(`INSERT INTO roles(name,description) VALUES(' Administrator','x') RETURNING id`)
	clerk := id(`INSERT INTO roles(name,description) VALUES('clerk 268','x') RETURNING id`)
	_, err := tx.Exec(ctx, `INSERT INTO reporting_datasets(company_id,key) VALUES($1,'mine')`, company)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SAVEPOINT before`)
	require.NoError(t, err)
	require.ErrorContains(t, run(name+".up.sql"), "save them and empty the tables first")
	_, err = tx.Exec(ctx, `ROLLBACK TO before`)
	require.NoError(t, err)
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM reporting_datasets WHERE company_id=$1`, company))
	_, err = tx.Exec(ctx, `DELETE FROM reporting_datasets`)
	require.NoError(t, err)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 3, id(`SELECT COUNT(*) FROM (VALUES('reporting_datasets'),('reporting_dataset_fields'),('report_runs')) t(name) WHERE TO_REGCLASS(t.name) IS NULL`))
	require.EqualValues(t, 2, id(`SELECT COUNT(*) FROM role_permissions r JOIN permissions p ON p.id=r.permission_id WHERE r.role_id=$1 AND p.name IN ('report.run','report.settings.manage')`, admin))
	require.Zero(t, id(`SELECT COUNT(*) FROM role_permissions WHERE role_id=$1`, clerk))
	require.EqualValues(t, 5, id(`INSERT INTO report_settings(company_id) VALUES($1) RETURNING smallest_group`, company))
	require.NoError(t, run(name+".down.sql"))
	require.Zero(t, id(`SELECT COUNT(*) FROM permissions WHERE name IN ('report.run','report.settings.manage')`))
	require.NoError(t, run(name+".up.sql"))
}
