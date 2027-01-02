//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestScheduleBeforeAndAfter000310: dates that are there stay as they are, whoever saw projects sees their schedule, and an
// earlier release finds its tasks again.
func TestScheduleBeforeAndAfter000310(t *testing.T) {
	const name = "000310_project_schedule"
	tx, run := rewind(t, "000311_project_baselines", name)
	exec := func(query string) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query)
		require.NoError(t, err)
	}
	refused := func(why, query string) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(t.Context(), query)
		require.ErrorContains(t, err, why)
		exec(`ROLLBACK TO before`)
	}
	text := func(query string) (said string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query).Scan(&said))
		return said
	}
	exec(`INSERT INTO companies(code,name) VALUES('PS310','x'),('PS310B','y')`)
	exec(`INSERT INTO projects(company_id,code,name,created_by) SELECT id,code,'x',(SELECT MIN(id) FROM users) FROM companies WHERE code LIKE 'PS310%'`)
	exec(`INSERT INTO project_tasks(project_id,code,name,status,starts_on,ends_on) SELECT p.id,t.code,'x',t.status,t.starts::date,t.ends::date FROM projects p,
		(VALUES('A','DONE','2026-01-05','2026-01-09'),('B','OPEN','2026-01-10',NULL),('C','CANCELLED',NULL,NULL)) t(code,status,starts,ends) WHERE p.code LIKE 'PS310%'`)
	exec(`ALTER TABLE project_milestones DROP CONSTRAINT project_milestones_status_check`) // from before 000171
	exec(`INSERT INTO project_milestones(project_id,name,status) SELECT id,'M','OLD' FROM projects WHERE code LIKE 'PS310%'`)
	exec(`ALTER TABLE project_milestones ADD CONSTRAINT project_milestones_status_check CHECK (status IN ('PENDING','COMPLETED','CANCELLED')) NOT VALID`)
	exec(`INSERT INTO roles(name,description) VALUES('PS310 reader','x'),('PS310 boss','x'),('PS310 clerk','x')`)
	exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r JOIN permissions p ON (r.name,p.name) IN (('PS310 reader','projects.view'),('PS310 boss','projects.manage'),('PS310 clerk','projects.time'))`)
	tasks := func() string {
		return text(`SELECT STRING_AGG(CONCAT_WS(' ',p.code,t.code,t.status,t.starts_on,t.ends_on),', ' ORDER BY p.code,t.code) FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE p.code LIKE 'PS310%'`)
	}
	before := tasks()

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, before, tasks())
	require.Equal(t, "{1,2,3,4,5}", text(`SELECT MIN(work_days::text) FROM projects WHERE code LIKE 'PS310%' AND plan_starts_on IS NULL`))
	require.Equal(t, "PS310 boss projects.schedule.manage, PS310 boss projects.schedule.view, PS310 reader projects.schedule.view",
		text(`SELECT STRING_AGG(r.name||' '||p.name,', ' ORDER BY r.name,p.name) FROM role_permissions h JOIN roles r ON r.id=h.role_id JOIN permissions p ON p.id=h.permission_id WHERE r.name LIKE 'PS310%' AND p.name LIKE 'projects.schedule.%'`))
	require.Equal(t, "3", text(`SELECT COUNT(*)::text FROM role_permissions h JOIN roles r ON r.id=h.role_id JOIN permissions p ON p.id=h.permission_id WHERE LOWER(r.name)='admin' AND p.name LIKE 'projects.schedule.%'`))

	const task = `(SELECT t.id FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE p.code='PS310' AND t.code=`
	refused("two_of_three", `UPDATE project_tasks SET duration_days=3 WHERE id=`+task+`'A')`)
	refused("duration", `UPDATE project_tasks SET duration_days=0 WHERE id=`+task+`'C')`)
	refused("finished", `UPDATE project_tasks SET finished_on='2026-01-05' WHERE id=`+task+`'B')`)
	refused("done_dates", `UPDATE project_tasks SET started_on='2026-01-06',finished_on='2026-01-05' WHERE id=`+task+`'A')`)
	refused("work_days", `UPDATE projects SET work_days='{}' WHERE code='PS310'`)
	refused("work_days", `UPDATE projects SET work_days='{1,8}' WHERE code='PS310'`)
	refused("milestone", `UPDATE project_tasks SET milestone_id=(SELECT m.id FROM project_milestones m JOIN projects p ON p.id=m.project_id WHERE p.code='PS310B') WHERE id=`+task+`'A')`)
	link := func(company, before, after, kind string) string {
		return `INSERT INTO project_task_dependencies(company_id,project_id,before_id,after_id,kind,created_by) SELECT c.id,p.id,` + before + `,` + after + `,'` + kind + `',p.created_by FROM projects p,companies c WHERE p.code='PS310' AND c.code='` + company + `'`
	}
	exec(link("PS310", task+`'A')`, task+`'B')`, "FS"))
	refused("before_id_after_id", link("PS310", task+`'A')`, task+`'B')`, "FS"))
	refused("check", link("PS310", task+`'A')`, task+`'A')`, "FS"))
	refused("kind_check", link("PS310", task+`'A')`, task+`'B')`, "XX"))
	refused("company_id", link("PS310B", task+`'A')`, task+`'B')`, "SS"))
	refused("before_id", link("PS310", `(SELECT t.id FROM project_tasks t JOIN projects p ON p.id=t.project_id WHERE p.code='PS310B' AND t.code='A')`, task+`'B')`, "SS"))

	// A project still goes with all that belongs to it, and an earlier release does not meet what it does not know.
	exec(`UPDATE project_tasks t SET milestone_id=m.id,duration_days=4 FROM project_milestones m WHERE m.project_id=t.project_id AND t.code='C'`)
	exec(`SAVEPOINT whole`)
	exec(`DELETE FROM projects WHERE code='PS310'`)
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM project_task_dependencies d JOIN companies c ON c.id=d.company_id WHERE c.code='PS310'`))
	exec(`ROLLBACK TO whole`)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, before, tasks())
	require.Equal(t, "0", text(`SELECT COUNT(*)::text FROM permissions WHERE name LIKE 'projects.schedule.%'`))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, before, tasks())
}

// TestBaselinesNeverChange000311: a project has one active baseline, which another replaces only with a reason, and nobody
// changes what was kept.
func TestBaselinesNeverChange000311(t *testing.T) {
	const name = "000311_project_baselines"
	tx, run := rewind(t, name)
	require.NoError(t, run(name+".up.sql"))
	exec := func(query string) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query)
		require.NoError(t, err)
	}
	refused := func(why, query string) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(t.Context(), query)
		require.ErrorContains(t, err, why)
		exec(`ROLLBACK TO before`)
	}
	exec(`INSERT INTO companies(code,name) VALUES('PB311','x')`)
	exec(`INSERT INTO projects(company_id,code,name,created_by) SELECT c.id,p.code,'x',(SELECT MIN(id) FROM users) FROM companies c,(VALUES('PB1'),('PB2')) p(code) WHERE c.code='PB311'`)
	exec(`INSERT INTO project_tasks(project_id,code,name) SELECT id,'T','T' FROM projects WHERE code IN ('PB1','PB2')`)
	exec(`INSERT INTO project_milestones(project_id,name) SELECT id,'M' FROM projects WHERE code='PB1'`)
	exec(`INSERT INTO project_baselines(company_id,project_id,number,name,counted_from,ends_on,work_days,holidays,taken_by) SELECT p.company_id,p.id,n,'B','2027-01-04','2027-01-05','{1}','{}',p.created_by FROM projects p,generate_series(1,2) n WHERE p.code IN ('PB1','PB2')`)
	line := func(baseline string) string {
		return `INSERT INTO project_baseline_tasks(company_id,project_id,baseline_id,task_id,code,name,starts_on,ends_on,duration_days,critical) SELECT p.company_id,p.id,(SELECT b.id FROM project_baselines b JOIN projects o ON o.id=b.project_id WHERE b.number=1 AND o.code='` + baseline + `'),t.id,'T','T','2027-01-04','2027-01-05',2,TRUE FROM projects p JOIN project_tasks t ON t.project_id=p.id WHERE p.code='PB1'`
	}
	exec(line("PB1"))
	refused("foreign key", line("PB2"))
	exec(`INSERT INTO project_baseline_milestones(company_id,project_id,baseline_id,milestone_id,name) SELECT p.company_id,p.id,b.id,m.id,'M' FROM projects p JOIN project_baselines b ON b.project_id=p.id AND b.number=1 JOIN project_milestones m ON m.project_id=p.id WHERE p.code='PB1'`)
	activate := func(number, replaces, reason string) string {
		return `INSERT INTO project_baseline_activations(company_id,project_id,baseline_id,replaces_id,reason,activated_by) SELECT p.company_id,p.id,b.id,(SELECT id FROM project_baselines WHERE project_id=p.id AND number=` + replaces + `),'` + reason + `',p.created_by FROM projects p JOIN project_baselines b ON b.project_id=p.id AND b.number=` + number + ` WHERE p.code='PB1'`
	}
	exec(activate("1", "0", ""))
	refused("activations_first", activate("2", "0", "x"))
	refused("check", activate("2", "1", " "))
	refused("check", activate("2", "2", "x"))
	exec(activate("2", "1", "x"))
	for _, table := range []string{"project_baselines", "project_baseline_tasks", "project_baseline_milestones", "project_baseline_activations"} {
		refused("never changes", `UPDATE `+table+` SET company_id=company_id WHERE company_id=(SELECT id FROM companies WHERE code='PB311')`)
		refused("never changes", `DELETE FROM `+table+` WHERE company_id=(SELECT id FROM companies WHERE code='PB311')`)
	}
	refused("foreign key", `DELETE FROM projects WHERE code='PB1'`)
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
