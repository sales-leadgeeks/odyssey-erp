//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReportTablesBeforeAndAfter000268: the tables that nothing used go, or are put aside if somebody has put something in
// them, and administrators may make reports.
func TestReportTablesBeforeAndAfter000268(t *testing.T) {
	const name = "000268_reports"
	tx, run := rewind(t, "000270_report_schedules", "000269_saved_reports", name)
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
	const gone = `SELECT COUNT(*) FROM (VALUES('reporting_datasets'),('reporting_dataset_fields'),('report_runs')) t(name) WHERE TO_REGCLASS(t.name) IS NULL`
	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 3, id(gone))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM before_000268_datasets WHERE company_id=$1 AND key='mine'`, company))
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM reporting_datasets WHERE company_id=$1 AND key='mine'`, company))
	require.Zero(t, id(gone))
	require.EqualValues(t, 1, id(`SELECT (TO_REGCLASS('before_000268_datasets') IS NULL)::int`))
	_, err = tx.Exec(ctx, `DELETE FROM reporting_datasets`)
	require.NoError(t, err)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT (TO_REGCLASS('before_000268_datasets') IS NULL)::int`), "empty ones are not kept")
	require.EqualValues(t, 3, id(gone))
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
	tx, run := rewind(t, "000270_report_schedules", name)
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

// TestScheduledReportTablesBeforeAndAfter000270: a time of a timetable has one run, and everything is of one company.
func TestScheduledReportTablesBeforeAndAfter000270(t *testing.T) {
	const name = "000270_report_schedules"
	tx, run := rewind(t, name)
	ctx := t.Context()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	do := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	refused := func(why, query string, args ...any) {
		t.Helper()
		do(`SAVEPOINT before`)
		_, err := tx.Exec(ctx, query, args...)
		require.ErrorContains(t, err, why)
		do(`ROLLBACK TO before`)
	}
	ours, theirs := id(`INSERT INTO companies(code,name) VALUES('RP270A','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('RP270B','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('rp270@example.test','x') RETURNING id`)
	do(`INSERT INTO report_settings(company_id,smallest_group) VALUES($1,7)`, ours)
	connection := id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref) VALUES($1,'awss3','storage','x','x') RETURNING id`, theirs)
	report := id(`INSERT INTO saved_reports(company_id,owner_id,name) VALUES($1,$2,'Sales') RETURNING id`, ours, user)
	do(`INSERT INTO saved_report_versions(report_id,version,company_id,definition,created_by) VALUES($1,1,$2,'{}',$3)`, report, ours, user)
	do(`SET CONSTRAINTS ALL IMMEDIATE`)

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 730, id(`SELECT smallest_group*100+keep_files_days FROM report_settings WHERE company_id=$1 AND NOT names_leave`, ours), "what a company has decided stays")
	const schedule = `INSERT INTO saved_report_schedules(company_id,report_id,owner_id,every,weekday,month_day,runs_at,format,connection_id) VALUES($1,$2,$3,$4,$5,$6,'07:00','CSV',$7) RETURNING id`
	refused("foreign key", schedule, theirs, report, user, "DAY", nil, nil, nil)
	refused("foreign key", schedule, ours, report, user, "DAY", nil, nil, connection)
	refused("check", schedule, ours, report, user, "WEEK", nil, nil, nil)
	refused("check", schedule, ours, report, user, "DAY", 1, nil, nil)
	refused("check", schedule, ours, report, user, "MONTH", nil, 32, nil)
	made := id(schedule, ours, report, user, "MONTH", nil, 31, nil)
	const runs = `INSERT INTO saved_report_runs(company_id,schedule_id,report_id,version,slot) VALUES($1,$2,$3,1,'2026-03-31 07:00+07') RETURNING id`
	first := id(runs, ours, made, report)
	refused("saved_report_runs_schedule_id_slot_key", runs, ours, made, report)
	const delivery = `INSERT INTO saved_report_deliveries(company_id,run_id,user_id) VALUES($1,$2,$3)`
	refused("foreign key", delivery, theirs, first, user)
	do(delivery, ours, first, user)
	refused("saved_report_deliveries_user", delivery, ours, first, user)
	do(`DELETE FROM saved_report_schedules WHERE id=$1`, made)
	require.Zero(t, id(`SELECT (SELECT COUNT(*) FROM saved_report_runs)+(SELECT COUNT(*) FROM saved_report_deliveries)`))
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 7, id(`SELECT smallest_group FROM report_settings WHERE company_id=$1`, ours))
	require.NoError(t, run(name+".up.sql"))
}
