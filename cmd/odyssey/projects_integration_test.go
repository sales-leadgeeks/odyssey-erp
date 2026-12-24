//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAProjectFromPlanToApprovedHours goes through the pages as a manager, a member, a
// reader and somebody of another company.
func TestAProjectFromPlanToApprovedHours(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		boss := f.user("boss", company, "projects.view", "projects.manage", "projects.time")
		worker := f.user("worker", company, "projects.time")
		second := f.user("second", company, "projects.manage")
		f.user("reader", company, "projects.view")
		away := f.user("away", other, "projects.view", "projects.manage", "projects.time")
		b, w, s, r, x := f.signIn("boss"), f.signIn("worker"), f.signIn("second"), f.signIn("reader"), f.signIn("away")
		get := func(c *sweepClient, path string) (int, string) {
			res := c.do(http.MethodGet, path, nil, nil)
			return res.Code, res.Body.String()
		}

		_, page := b.tell("/projects/workspace", url.Values{"code": {"P1"}, "name": {"New shop"}, "currency": {"USD"}, "manager_id": {fmt.Sprint(boss)}})
		require.Contains(t, page, "Project created")
		project := f.id(`SELECT id FROM projects WHERE company_id=$1 AND code='P1'`, company)
		home := fmt.Sprintf("/projects/workspace/%d", project)
		_, page = b.tell("/projects/workspace", url.Values{"code": {"P1"}, "name": {"Again"}})
		require.Contains(t, page, "This code is taken")
		_, page = b.tell("/projects/workspace", url.Values{"code": {"P2"}, "name": {"Theirs"}, "manager_id": {fmt.Sprint(away)}})
		require.Contains(t, page, "does not work in this company")

		_, page = b.tell(home+"/members", url.Values{"user_id": {fmt.Sprint(worker)}, "rate": {"12.50"}})
		require.Contains(t, page, "Member saved")
		_, _ = b.tell(home+"/members", url.Values{"user_id": {fmt.Sprint(worker)}})
		require.Equal(t, "12.5", f.text(`SELECT TRIM_SCALE(billable_rate)::text FROM project_members WHERE project_id=$1 AND user_id=$2`, project, worker), "a blank rate changes nothing")
		_, page = b.tell(fmt.Sprintf("%s/members/%d/remove", home, boss), nil)
		require.Contains(t, page, "Choose another manager first")
		_, page = b.tell(home+"/members", url.Values{"user_id": {fmt.Sprint(away)}, "rate": {"1"}})
		require.Contains(t, page, "does not work in this company")
		task := func(code string, more ...string) (string, int64) {
			form := url.Values{"code": {code}, "name": {"Task " + code}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			_, page := b.tell(home+"/tasks", form)
			return page, f.id(`SELECT COALESCE(MAX(id),0) FROM project_tasks WHERE project_id=$1 AND code=$2`, project, code)
		}
		page, plan := task("T1", "starts_on", "2026-01-05", "ends_on", "2026-01-20", "assignee_id", fmt.Sprint(worker), "estimated_hours", "40")
		require.Contains(t, page, "Task saved")
		page, _ = task("T2", "starts_on", "2026-01-05", "ends_on", "2026-01-01")
		require.Contains(t, page, "The end is before the start")
		page, _ = task("T2", "assignee_id", fmt.Sprint(second))
		require.Contains(t, page, "Only members of the project")
		_, page = get(b, fmt.Sprintf("%s/tasks/%d", home, plan))
		require.Contains(t, page, `name="starts_on" value="2026-01-05"`, "or saving the form would clear it")
		require.Contains(t, page, `name="ends_on" value="2026-01-20"`)
		_, page = b.tell(home+"/milestones", url.Values{"name": {"Opening day"}, "due_date": {"2026-02-01"}})
		require.Contains(t, page, "Milestone added")
		code, page := get(r, "/projects/gantt?project="+fmt.Sprint(project))
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, page, "T1 — Task T1")
		require.Contains(t, page, "Opening day")
		require.Contains(t, page, "Late")
		code, page = get(r, home)
		require.Equal(t, http.StatusOK, code)
		require.NotContains(t, page, "12.5", "the rate is for who manages projects")
		require.NotContains(t, page, `method="post" action="`+home)

		// Hours
		today := time.Now().UTC().Format(time.DateOnly)
		book := func(c *sweepClient, path string, more ...string) string {
			form := url.Values{"task_id": {fmt.Sprint(plan)}, "work_date": {today}, "hours": {"7.5"}, "description": {"Shelves"}, "billable": {"1"}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			_, page := c.tell(path, form)
			return page
		}
		sheets := func() string {
			return f.text(`SELECT COALESCE(STRING_AGG(status||' '||TRIM_SCALE(hours)||'x'||TRIM_SCALE(billable_rate),', ' ORDER BY id),'') FROM timesheets WHERE project_id=$1`, project)
		}
		require.Contains(t, book(w, "/projects/hours"), "Hours saved as a draft")
		require.Contains(t, book(w, "/projects/hours", "hours", "17"), "More than 24 hours in one day")
		require.Contains(t, book(w, "/projects/hours", "work_date", time.Now().AddDate(0, 0, 5).Format(time.DateOnly)), "not come yet")
		require.Contains(t, book(w, "/projects/hours", "hours", "-3"), "not valid")
		require.Equal(t, "DRAFT 7.5x12.5", sheets())
		sheet := f.id(`SELECT id FROM timesheets WHERE project_id=$1`, project)
		one := url.Values{"sheet": {fmt.Sprint(sheet)}}
		with := func(more ...string) url.Values {
			form := url.Values{"sheet": one["sheet"]}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			return form
		}
		_, page = b.tell("/projects/hours/submit", one)
		require.Contains(t, page, "Not found", "only its owner submits an entry")
		_, page = w.tell("/projects/hours/decisions", with("action", "approve"))
		require.Contains(t, page, "Somebody else decides about your own hours")
		_, page = w.tell("/projects/hours/submit", one)
		require.Contains(t, page, "Hours submitted")
		require.Contains(t, book(w, fmt.Sprintf("/projects/hours/%d", sheet), "hours", "8"), "")
		require.Equal(t, "SUBMITTED 7.5x12.5", sheets(), "what waits for a decision does not change")

		decide := func(c *sweepClient, more ...string) string {
			_, page := c.tell("/projects/hours/decisions", with(more...))
			return page
		}
		f.exec(`DELETE FROM fx_daily_rates WHERE base_currency='IDR' AND quote_currency='USD'`)
		require.Contains(t, decide(s, "action", "approve"), "The manager of the project decides")
		require.Contains(t, decide(b, "action", "reject"), "Enter the reason")
		require.Contains(t, decide(b, "action", "approve"), "no exchange rate", "the project is in another currency")
		require.Equal(t, "SUBMITTED 7.5x12.5", sheets())
		require.Contains(t, decide(b, "action", "reject", "note", "Wrong task"), "Hours rejected")
		_, page = get(w, "/projects/hours")
		require.Contains(t, page, "Wrong task")
		require.Contains(t, book(w, fmt.Sprintf("/projects/hours/%d", sheet), "hours", "8"), "Hours saved as a draft")
		_, _ = w.tell("/projects/hours/submit", one)
		f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',$1::date,15000.5,'MANUAL')`, today)
		require.Contains(t, decide(b, "action", "approve"), "Hours approved")
		require.Equal(t, "8 IDR 15000.5 1500050 "+fmt.Sprint(boss), f.text(`SELECT TRIM_SCALE(hours)||' '||base_currency||' '||TRIM_SCALE(fx_rate)||' '||TRIM_SCALE(base_amount)||' '||decided_by FROM timesheets WHERE id=$1`, sheet))
		require.Contains(t, decide(b, "action", "approve"), "Its status has changed", "once")

		// The hours of the manager are for somebody else.
		require.Contains(t, book(b, "/projects/hours", "hours", "2", "billable", ""), "Hours saved as a draft")
		one = url.Values{"sheet": {f.text(`SELECT id::text FROM timesheets WHERE project_id=$1 AND employee_id=$2`, project, boss)}}
		_, _ = b.tell("/projects/hours/submit", one)
		require.Contains(t, decide(b, "action", "approve"), "Somebody else decides about your own hours")
		require.Contains(t, decide(s, "action", "approve"), "Hours approved")

		// It ends when nothing in it is open.
		status := func(to, reason string) string {
			_, page := b.tell(home+"/status", url.Values{"status": {to}, "reason": {reason}})
			return page
		}
		require.Contains(t, status("COMPLETED", ""), "that are not finished")
		_, page = b.tell(fmt.Sprintf("%s/tasks/%d", home, plan), url.Values{"code": {"T1"}, "name": {"Task T1"}, "status": {"DONE"}, "starts_on": {"2026-01-05"}, "ends_on": {"2026-01-20"}})
		require.Contains(t, page, "Task saved")
		_, _ = b.tell(fmt.Sprintf("%s/milestones/%d", home, f.id(`SELECT id FROM project_milestones WHERE project_id=$1`, project)), url.Values{"status": {"COMPLETED"}})
		require.Contains(t, status("COMPLETED", ""), "Project status changed")
		page, _ = task("T9")
		require.Contains(t, page, "does not take changes")
		require.NotContains(t, book(w, "/projects/hours"), "Hours saved")
		require.Contains(t, status("OPEN", ""), "Enter the reason")
		require.Contains(t, status("OPEN", "One more shelf"), "Project status changed")

		// Who may not
		for _, path := range []string{home, "/projects/gantt?project=" + fmt.Sprint(project), fmt.Sprintf("%s/tasks/%d", home, plan)} {
			code, page = get(x, path)
			require.Equal(t, http.StatusNotFound, code, path)
			require.NotContains(t, page, "New shop")
		}
		_, page = get(x, "/projects/workspace")
		require.NotContains(t, page, "New shop")
		require.Equal(t, http.StatusNotFound, x.do(http.MethodPost, home+"/members", url.Values{"user_id": {fmt.Sprint(away)}}, nil).Code)
		require.Equal(t, http.StatusForbidden, r.do(http.MethodPost, home, url.Values{"name": {"Mine"}}, nil).Code)
		code, _ = get(w, home)
		require.Equal(t, http.StatusForbidden, code)
		code, _ = get(r, "/projects/hours")
		require.Equal(t, http.StatusForbidden, code)
		code, _ = get(x, fmt.Sprintf("/projects/hours/%d", sheet))
		require.Equal(t, http.StatusNotFound, code)
		require.Equal(t, "timesheet.approved,timesheet.rejected,timesheet.saved,timesheet.submitted", f.text(`SELECT STRING_AGG(DISTINCT action,',' ORDER BY action) FROM audit_logs WHERE entity='timesheet' AND entity_id=$1::text AND meta->>'company_id'=$2`, fmt.Sprint(sheet), fmt.Sprint(company)))
	})
}

// TestHoursAtTheSameTime: a day has 24 hours however many entries come at once, and each
// decision is made once.
func TestHoursAtTheSameTime(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	boss := f.user("boss", company, "projects.manage")
	f.user("second", company, "projects.manage")
	worker := f.user("worker", company, "projects.time")
	project := f.id(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,'P','P',$2) RETURNING id`, company, boss)
	task := f.id(`INSERT INTO project_tasks(project_id,code,name) VALUES($1,'T','T') RETURNING id`, project)
	f.exec(`INSERT INTO project_members(project_id,user_id,billable_rate) VALUES($1,$2,10)`, project, worker)
	w, b, s := f.signIn("worker"), f.signIn("boss"), f.signIn("second")
	day := time.Now().UTC().Format(time.DateOnly)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			w.do(http.MethodPost, "/projects/hours", url.Values{"task_id": {fmt.Sprint(task)}, "work_date": {day}, "hours": {"7"}, "billable": {"1"}}, nil)
		})
	}
	wg.Wait()
	require.EqualValues(t, 21, f.id(`SELECT SUM(hours)::bigint FROM timesheets WHERE employee_id=$1`, worker))
	ids := strings.Split(f.text(`SELECT STRING_AGG(id::text,',') FROM timesheets WHERE employee_id=$1`, worker), ",")
	w.do(http.MethodPost, "/projects/hours/submit", url.Values{"sheet": ids}, nil)
	for i, c := range []*sweepClient{b, s, b, s} {
		wg.Go(func() {
			action := []string{"approve", "reject"}[i/2]
			c.do(http.MethodPost, "/projects/hours/decisions", url.Values{"sheet": ids, "action": {action}, "note": {"x"}}, nil)
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, f.id(`SELECT COUNT(DISTINCT status) FROM timesheets WHERE employee_id=$1 AND status IN ('APPROVED','REJECTED')`, worker))
	require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='timesheet' AND action IN ('timesheet.approved','timesheet.rejected') AND meta->>'company_id'=$1`, fmt.Sprint(company)))
}

// TestHoursOfSomebodyWhoHasLeft do not hold up a project, and its manager decides
// without managing other projects.
func TestHoursOfSomebodyWhoHasLeft(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		lead := f.user("lead", company, "projects.time")
		f.user("office", company, "projects.manage")
		left := f.user("left", company, "projects.time")
		project := f.id(`INSERT INTO projects(company_id,code,name,manager_id,created_by) VALUES($1,'P','P',$2,$2) RETURNING id`, company, lead)
		other := f.id(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,'Q','Q',$2) RETURNING id`, company, lead)
		sheet := func(project int64, status, rate string) string {
			task := f.id(`INSERT INTO project_tasks(project_id,code,name,status) VALUES($1,$2,'T','DONE') RETURNING id`, project, status+rate)
			return f.text(`INSERT INTO timesheets(company_id,project_id,task_id,employee_id,work_date,hours,billable_rate,status) VALUES($1,$2,$3,$4,'2026-01-05',3,$5::numeric,$6) RETURNING id::text`, company, project, task, left, rate, status)
		}
		draft, free, elsewhere := sheet(project, "DRAFT", "10"), sheet(project, "SUBMITTED", "0"), sheet(other, "SUBMITTED", "10")
		f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, left)
		l, o := f.signIn("lead"), f.signIn("office")
		complete := func() string {
			_, page := o.tell(fmt.Sprintf("/projects/workspace/%d/status", project), url.Values{"status": {"COMPLETED"}})
			return page
		}
		decideAs := func(c *sweepClient, sheet, action, seen string) string {
			_, page := c.tell("/projects/hours/decisions", url.Values{"sheet": {sheet}, "action": {action}, "note": {"left"}, "status": {seen}})
			return page
		}
		decide := func(c *sweepClient, sheet, action string) string { return decideAs(c, sheet, action, "") }
		require.Contains(t, complete(), "that are not finished")
		page := l.do(http.MethodGet, "/projects/hours/decisions?all=1", nil, nil).Body.String()
		require.Contains(t, page, `value="`+free+`"`)
		require.Contains(t, page, "No rate")
		require.NotContains(t, page, "Q Q", "other projects are not the lead's")
		require.Contains(t, l.do(http.MethodGet, "/projects/hours/decisions?status=DRAFT", nil, nil).Body.String(), `value="`+draft+`"`)
		require.Contains(t, l.do(http.MethodGet, "/projects/hours", nil, nil).Body.String(), `href="/projects/hours/decisions"`)
		require.Contains(t, decide(l, elsewhere, "approve"), "The manager of the project decides")
		require.Contains(t, decide(l, draft, "approve"), "Its status has changed")
		require.Contains(t, decideAs(l, draft, "reject", "DRAFT"), "Hours rejected")
		require.Contains(t, decide(l, free, "approve"), "Hours approved")
		require.Contains(t, decideAs(l, free, "reject", "SUBMITTED"), "Its status has changed", "an old page takes nothing back")
		require.Contains(t, decideAs(l, free, "reject", "APPROVED"), "Hours rejected", "the list of approved hours does")
		require.Equal(t, "REJECTED", f.text(`SELECT status||COALESCE(base_amount::text,'') FROM timesheets WHERE id=$1::bigint`, free))
		require.Contains(t, complete(), "Project status changed")
		require.Contains(t, decide(o, elsewhere, "approve"), "Hours approved")
		f.exec(`UPDATE projects SET status='COMPLETED' WHERE id=$1`, other)
		require.Contains(t, decideAs(o, elsewhere, "reject", "APPROVED"), "does not take changes")
		require.Contains(t, decide(o, elsewhere, "lock"), "Hours locked")
		require.Contains(t, decideAs(o, elsewhere, "reject", "APPROVED"), "Its status has changed")
	})
}
