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

// TestSavedReportTablesBeforeAndAfter000269: a report has the version that it names, and one of its own company.
func TestSavedReportTablesBeforeAndAfter000269(t *testing.T) {
	const name = "000269_saved_reports"
	tx, run := rewind(t, name)
	ctx := t.Context()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	refused := func(why, query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, `SAVEPOINT before`)
		require.NoError(t, err)
		if _, err = tx.Exec(ctx, query, args...); err == nil {
			_, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`)
		}
		require.ErrorContains(t, err, why)
		_, err = tx.Exec(ctx, `ROLLBACK TO before`)
		require.NoError(t, err)
	}
	admin := id(`INSERT INTO roles(name,description) VALUES('ADMIN 269','x') RETURNING id`)
	_, err := tx.Exec(ctx, `UPDATE roles SET name=CASE WHEN id=$1 THEN ' Admin ' ELSE name END`, admin)
	require.NoError(t, err)
	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM role_permissions r JOIN permissions p ON p.id=r.permission_id WHERE r.role_id=$1 AND p.name='report.share'`, admin))
	ours, theirs := id(`INSERT INTO companies(code,name) VALUES('RP269A','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('RP269B','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('rp269@example.test','x') RETURNING id`)
	refused("saved_reports_version_fkey", `INSERT INTO saved_reports(company_id,owner_id,name) VALUES($1,$2,'No version')`, ours, user)
	report := id(`WITH r AS (INSERT INTO saved_reports(company_id,owner_id,name) VALUES($1,$2,'Sales') RETURNING id) SELECT id FROM r`, ours, user)
	refused("foreign key", `INSERT INTO saved_report_versions(report_id,version,company_id,definition,created_by) VALUES($1,1,$2,'{}',$3)`, report, theirs, user)
	_, err = tx.Exec(ctx, `INSERT INTO saved_report_versions(report_id,version,company_id,definition,created_by) VALUES($1,1,$2,'{}',$3)`, report, ours, user)
	require.NoError(t, err)
	refused("saved_reports_name", `INSERT INTO saved_reports(company_id,owner_id,name) VALUES($1,$2,'SALES')`, ours, user)
	refused("foreign key", `INSERT INTO dashboard_widgets(company_id,user_id,report_id,place) VALUES($1,$2,$3,1)`, theirs, user, report)
	refused("check", `INSERT INTO dashboard_widgets(company_id,user_id,place) VALUES($1,$2,1)`, ours, user)
	_, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`)
	require.NoError(t, err)
	require.NoError(t, run(name+".down.sql"))
	require.Zero(t, id(`SELECT COUNT(*) FROM permissions WHERE name='report.share'`))
	require.NoError(t, run(name+".up.sql"))
}
