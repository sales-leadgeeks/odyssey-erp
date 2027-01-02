//go:build integration

package main

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fields makes a form of names and values.
func fields(pairs ...string) url.Values {
	form := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	return form
}

// planSuite is a project of company A with somebody who plans it.
type planSuite struct {
	*httpSuite
	company, other, project, boss int64
	home, schedule                string
	planner                       *sweepClient
}

func newPlanSuite(t *testing.T, profile string) *planSuite {
	f := &planSuite{httpSuite: newHTTPSuiteFor(t, profile)}
	f.company, _, _ = f.httpSuite.company("A")
	f.other, _, _ = f.httpSuite.company("B")
	f.boss = f.user("boss", f.company, "projects.view", "projects.manage", "projects.schedule.view", "projects.schedule.manage")
	f.planner = f.signIn("boss")
	_, page := f.planner.tell("/projects/workspace", fields("code", "P", "name", "Shop / Store"))
	require.Contains(t, page, "Project created")
	f.project = f.id(`SELECT id FROM projects WHERE company_id=$1`, f.company)
	f.home = fmt.Sprintf("/projects/workspace/%d", f.project)
	f.schedule = f.home + "/schedule"
	return f
}

// task adds one and returns its id.
func (f *planSuite) task(code string, more ...string) int64 {
	f.t.Helper()
	_, page := f.planner.tell(f.home+"/tasks", fields(append([]string{"code", code, "name", "Task " + code}, more...)...))
	require.Contains(f.t, page, "Task saved")
	return f.id(`SELECT id FROM project_tasks WHERE project_id=$1 AND code=$2`, f.project, code)
}

func (f *planSuite) plan(task int64, more ...string) string {
	f.t.Helper()
	_, page := f.planner.tell(fmt.Sprintf("%s/tasks/%d", f.schedule, task), fields(more...))
	return page
}

func (f *planSuite) link(before, after int64, kind, lag string) string {
	f.t.Helper()
	_, page := f.planner.tell(fmt.Sprintf("%s/tasks/%d/links", f.schedule, after), fields("before_id", fmt.Sprint(before), "kind", kind, "lag_days", lag))
	return page
}

// row is the text of a task in the table of the schedule.
func (f *planSuite) row(code string) string {
	f.t.Helper()
	page := f.planner.do(http.MethodGet, f.schedule, nil, nil).Body.String()
	page, _, _ = strings.Cut(page, "</tbody>")
	for _, row := range strings.Split(page, `<tr role="row">`)[2:] { // after the heading
		if strings.Contains(row, code+" — ") {
			row = regexp.MustCompile(`(?s)<span class="schedule-table__label".*?</span>|<svg.*?</svg>|<[^>]*>`).ReplaceAllString(row, " ")
			return html.UnescapeString(strings.Join(strings.Fields(row), " "))
		}
	}
	f.t.Fatalf("no row of %s", code)
	return ""
}

// TestAProjectIsPlanned follows a plan on its pages: working days, links, dates that stay, a milestone, and what really
// happened.
func TestAProjectIsPlanned(t *testing.T) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newPlanSuite(t, profile)
			created := f.text(`SELECT created_at::date::text FROM projects WHERE id=$1`, f.project)
			a, b := f.task("A", "duration_days", "5"), f.task("B")
			get := func(c *sweepClient, path string) (int, string) {
				res := c.do(http.MethodGet, path, nil, nil)
				return res.Code, res.Body.String()
			}
			_, page := get(f.planner, f.schedule)
			require.Regexp(t, `Counted from</span> `+created+`, <span>[^<]*the day this project was created`, page)
			require.Contains(t, page, "Without dates")

			// Six days a week and a holiday of the company: A goes from Friday 1 to Thursday 7 January, as Saturday counts
			// and Monday does not.
			f.exec(`INSERT INTO hr_holidays(company_id,holiday_date,name) VALUES($1,'2027-01-04','x'),($2,'2027-01-05','theirs')`, f.company, f.other)
			calendar := fields("plan_starts_on", "2027-01-01", "work_days", "1", "work_days", "2", "work_days", "3", "work_days", "4", "work_days", "5", "work_days", "6")
			_, page = f.planner.tell(f.schedule, calendar)
			require.Contains(t, page, "Calendar of the project saved")
			require.Regexp(t, `Counted from</span> 2027-01-01, <span>[^<]*set for this project`, page)
			require.Contains(t, f.row("A"), "2027-01-01 – 2027-01-07 5 ")
			_, page = f.planner.tell(f.schedule, fields("plan_starts_on", "2027-01-01"))
			require.Contains(t, page, "Choose at least one working day")
			_, page = f.planner.tell(f.schedule, fields("work_days", "8"))
			require.Contains(t, page, "not valid")

			require.Contains(t, f.link(a, b, "FS", "2"), "Link added")
			require.Contains(t, f.row("B"), "2027-01-11 – 2027-01-11 1 2027-01-11 – 2027-01-11 0 A FS +2", "Friday 8 and Saturday 9 pass, and nobody works on Sunday")
			require.Contains(t, f.row("B"), "No duration, counts as a day")
			require.Contains(t, f.link(a, b, "FS", "0"), "This link is there already")
			require.Contains(t, f.link(b, a, "SS", "0"), "already waits for this one")
			require.Contains(t, f.link(a, a, "FS", "0"), "cannot wait for itself")
			require.Contains(t, f.link(a, b, "XX", "0"), "not valid")
			require.Contains(t, f.link(a, b, "FF", "1001"), "not valid")
			c := f.task("C", "duration_days", "1")
			require.Contains(t, f.link(b, c, "FS", "0"), "Link added")
			require.Contains(t, f.link(c, a, "FS", "-5"), "already waits for this one", "through B")
			require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM project_task_dependencies WHERE project_id=$1`, f.project))

			// A date that somebody enters stays where it is, and the page says what it breaks.
			require.Contains(t, f.plan(b, "duration_days", "2", "starts_on", "2027-01-05", "ends_on", "2027-01-06"), "at most two")
			require.Contains(t, f.plan(b, "duration_days", "2", "starts_on", "2027-01-05"), "Plan of the task saved")
			require.Contains(t, f.row("B"), "Conflict")
			require.Contains(t, f.row("B"), "2027-01-05 – 2027-01-06 2")
			_, page = get(f.planner, f.schedule)
			require.Regexp(t, `(?s)Does not go with fixed dates.*B — Task B</span> <span>[^<]*starts too early for</span> <span data-verbatim>A — Task A</span> FS (?:\+|&#43;)2 \(<span>[^<]*working days missing</span>: 5\)`, page)
			require.Contains(t, f.row("A"), "-5", "A would have to be done five days earlier")
			require.Contains(t, f.row("A"), "Critical")
			f.exec(`INSERT INTO hr_holidays(company_id,holiday_date,name) VALUES($1,'2027-01-05','x')`, f.company)
			_, page = get(f.planner, f.schedule)
			require.Regexp(t, `has a date on a day off</span>: 2027-01-05`, page)
			require.Equal(t, "2027-01-05", f.text(`SELECT starts_on::text FROM project_tasks WHERE id=$1`, b))

			// A milestone that its tasks miss.
			_, _ = f.planner.tell(f.home+"/milestones", fields("name", "Open / Ready", "due_date", "2027-01-06"))
			milestone := f.id(`SELECT id FROM project_milestones WHERE project_id=$1`, f.project)
			require.Contains(t, f.plan(c, "duration_days", "1", "milestone_id", fmt.Sprint(milestone)), "Plan of the task saved")
			_, page = get(f.planner, f.schedule)
			require.Regexp(t, `<span data-verbatim>Open / Ready</span> <span>[^<]*is due on</span> 2027-01-06, <span>[^<]*its tasks end on</span> 2027-01-08 \(<span>[^<]*later</span>: 2\)`, page)
			require.Contains(t, page, `<span data-verbatim>P Shop / Store</span>`)

			// What really happened.
			today := f.text(`SELECT CURRENT_DATE::text`)
			state := func(task int64) string {
				return f.text(`SELECT status||' '||COALESCE(started_on::text,'-')||' '||COALESCE(finished_on::text,'-') FROM project_tasks WHERE id=$1`, task)
			}
			move := func(status string) {
				t.Helper()
				_, page := f.planner.tell(fmt.Sprintf("%s/tasks/%d", f.home, a), fields("code", "A", "name", "Task A", "duration_days", "5", "status", status))
				require.Contains(t, page, "Task saved")
			}
			require.Contains(t, f.plan(a, "duration_days", "5", "finished_on", "2026-12-31"), "has ended when its status is DONE")
			move("IN_PROGRESS")
			require.Equal(t, "IN_PROGRESS "+today+" -", state(a))
			require.Contains(t, f.plan(a, "duration_days", "5", "started_on", "2026-12-30"), "Plan of the task saved")
			move("DONE")
			require.Equal(t, "DONE 2026-12-30 "+today, state(a))
			require.Contains(t, f.plan(a, "duration_days", "5", "started_on", "2026-12-30", "finished_on", "2026-12-29"), "The end is before the start")
			require.Contains(t, f.plan(a, "duration_days", "5", "started_on", time.Now().AddDate(0, 0, 9).Format(time.DateOnly)), "has not happened")
			require.Contains(t, f.plan(a, "duration_days", "5", "started_on", "2026-12-30", "finished_on", "2026-12-31"), "Plan of the task saved")
			require.Contains(t, f.row("A"), "2026-12-30 – 2026-12-31 2 - -")
			move("DONE")
			require.Equal(t, "DONE 2026-12-30 2026-12-31", state(a), "saving it again changes nothing")
			move("CANCELLED")
			require.Equal(t, "CANCELLED 2026-12-30 2026-12-31", state(a), "a cancelled task keeps both")
			move("OPEN")
			require.Equal(t, "OPEN 2026-12-30 -", state(a), "work that is opened again has begun")
			require.Contains(t, f.row("A"), "Started 2026-12-30", "or nobody knows why it does not wait")
			move("IN_PROGRESS")
			require.Equal(t, "IN_PROGRESS 2026-12-30 -", state(a), "and did so on that day")
			require.NotContains(t, f.row("A"), "Started")

			// A form from before there were durations does not clear one.
			form := func(more ...string) string {
				_, page := f.planner.tell(fmt.Sprintf("%s/tasks/%d", f.home, a), fields(append([]string{"code", "A", "name", "Task A", "status", "IN_PROGRESS"}, more...)...))
				return page
			}
			duration := func() string {
				return f.text(`SELECT COALESCE(duration_days::text,'-') FROM project_tasks WHERE id=$1`, a)
			}
			require.Contains(t, form(), "Task saved")
			require.Equal(t, "5", duration())
			require.Contains(t, form("starts_on", "2027-01-05", "ends_on", "2027-01-06"), "at most two")
			require.Contains(t, form("duration_days", ""), "Task saved")
			require.Equal(t, "-", duration())
			f.exec(`UPDATE project_tasks SET started_on=NULL,status='DONE' WHERE id=$1`, a)
			move("DONE")
			require.Equal(t, "DONE - -", state(a), "nobody knows when work from before ended")

			link := f.id(`SELECT id FROM project_task_dependencies WHERE project_id=$1 AND after_id=$2`, f.project, b)
			_, page = f.planner.tell(fmt.Sprintf("%s/links/%d/remove", f.schedule, link), nil)
			require.Contains(t, page, "Link removed")
			require.Contains(t, page, "waits for no other task")
			require.Equal(t, "project.calendar_changed project.link_added project.link_removed project.task_planned",
				f.text(`SELECT STRING_AGG(DISTINCT action,' ' ORDER BY action) FROM audit_logs WHERE entity='project' AND entity_id=$1::text AND action IN ('project.calendar_changed','project.task_planned','project.link_added','project.link_removed')`, fmt.Sprint(f.project)))

			_, page = f.planner.tell(f.home+"/status", fields("status", "CANCELLED", "reason", "x"))
			require.Contains(t, page, "Project status changed")
			require.Contains(t, f.link(a, b, "FS", "0"), "does not take changes")
			_, page = get(f.planner, f.schedule)
			require.NotContains(t, page, `name="plan_starts_on"`)
			require.Contains(t, page, "B — Task B")
		})
	}
}

// TestWhoPlansProjects: seeing a project, seeing its schedule and planning it are rights of their own, and nobody reaches
// into another company or another project.
func TestWhoPlansProjects(t *testing.T) {
	f := newPlanSuite(t, "full")
	a, b := f.task("A", "duration_days", "5"), f.task("B", "duration_days", "1")
	require.Contains(t, f.link(a, b, "FS", "0"), "Link added")
	link := f.id(`SELECT id FROM project_task_dependencies WHERE project_id=$1`, f.project)
	f.user("reader", f.company, "projects.schedule.view")
	f.user("office", f.company, "projects.view", "projects.manage")
	f.user("away", f.other, "projects.view", "projects.manage", "projects.schedule.view", "projects.schedule.manage")
	task := fmt.Sprintf("%s/tasks/%d", f.schedule, b)
	changes := map[string]url.Values{
		f.schedule:      fields("work_days", "1"),
		task:            fields("duration_days", "9"),
		task + "/links": fields("before_id", fmt.Sprint(a), "kind", "SS"),
		fmt.Sprintf("%s/links/%d/remove", f.schedule, link): nil,
	}
	before := f.text(`SELECT STRING_AGG(t::text,'') FROM project_tasks t WHERE project_id=$1`, f.project) + f.text(`SELECT STRING_AGG(t::text,'') FROM project_task_dependencies t WHERE project_id=$1`, f.project) + f.text(`SELECT p::text FROM projects p WHERE id=$1`, f.project)
	for name, codes := range map[string][3]int{"reader": {200, 403, 403}, "office": {403, 403, 403}, "away": {404, 404, 404}} {
		c := f.signIn(name)
		require.Equal(t, codes[0], c.do(http.MethodGet, f.schedule, nil, nil).Code, name)
		require.Equal(t, codes[1], c.do(http.MethodGet, task, nil, nil).Code, name)
		for path, form := range changes {
			require.Equal(t, codes[2], c.do(http.MethodPost, path, form, nil).Code, "%s %s", name, path)
		}
	}
	require.Equal(t, before, f.text(`SELECT STRING_AGG(t::text,'') FROM project_tasks t WHERE project_id=$1`, f.project)+f.text(`SELECT STRING_AGG(t::text,'') FROM project_task_dependencies t WHERE project_id=$1`, f.project)+f.text(`SELECT p::text FROM projects p WHERE id=$1`, f.project))
	page := f.signIn("reader").do(http.MethodGet, f.schedule, nil, nil).Body.String()
	require.NotContains(t, page, `<form class="form-grid"`)
	require.NotContains(t, page, task)
	require.Contains(t, f.signIn("office").do(http.MethodGet, f.home, nil, nil).Body.String(), `href="/projects/gantt?project=`, "who may not see the schedule is led to the dates")
	require.Contains(t, f.planner.do(http.MethodGet, f.home, nil, nil).Body.String(), `href="`+f.schedule+`"`)

	// Another project of the same company.
	_, _ = f.planner.tell("/projects/workspace", fields("code", "Q", "name", "Other"))
	q := f.id(`SELECT id FROM projects WHERE company_id=$1 AND code='Q'`, f.company)
	foreign := f.id(`INSERT INTO project_tasks(project_id,code,name) VALUES($1,'X','X') RETURNING id`, q)
	mile := f.id(`INSERT INTO project_milestones(project_id,name) VALUES($1,'X') RETURNING id`, q)
	require.Contains(t, f.link(foreign, b, "FS", "0"), "Not found")
	require.Contains(t, f.plan(b, "duration_days", "1", "milestone_id", fmt.Sprint(mile)), "Not found")
	_, page = f.planner.tell(fmt.Sprintf("/projects/workspace/%d/schedule/links/%d/remove", q, link), nil)
	require.Contains(t, page, "Not found")
	require.Equal(t, http.StatusNotFound, f.planner.do(http.MethodGet, fmt.Sprintf("%s/tasks/%d", f.schedule, foreign), nil, nil).Code)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM project_task_dependencies WHERE company_id=$1`, f.company))
}

// TestTwoHalvesOfACircle are added by two people at the same moment, and only one of them stays.
func TestTwoHalvesOfACircle(t *testing.T) {
	f := newPlanSuite(t, "full")
	a, b := f.task("A"), f.task("B")
	half := func(before, after int64) func() {
		c := f.signIn("boss")
		return func() {
			c.do(http.MethodPost, fmt.Sprintf("%s/tasks/%d/links", f.schedule, after), fields("before_id", fmt.Sprint(before), "kind", "FS"), nil)
		}
	}
	f.queue(`SELECT 1 FROM projects WHERE id=$1 FOR UPDATE`, f.project, half(a, b), half(b, a))
	require.Equal(t, fmt.Sprint(a, " ", b), f.text(`SELECT STRING_AGG(before_id||' '||after_id,', ') FROM project_task_dependencies WHERE project_id=$1`, f.project))
	require.Equal(t, http.StatusOK, f.planner.do(http.MethodGet, f.schedule, nil, nil).Code)
}

// TestABaselineAgainstThePlan: what was kept stays as it was, whatever happens to the plan, and another takes its place
// only with the right to do so and a reason.
func TestABaselineAgainstThePlan(t *testing.T) {
	f := newPlanSuite(t, "full")
	f.exec(`INSERT INTO hr_holidays(company_id,holiday_date,name) VALUES($1,'2027-01-05','x'),($1,'2027-03-01','later')`, f.company)
	_, _ = f.planner.tell(f.schedule, fields("plan_starts_on", "2027-01-04", "work_days", "1", "work_days", "2", "work_days", "3", "work_days", "4", "work_days", "5"))
	take := func(c *sweepClient, name string, more ...string) string {
		_, page := c.tell(f.schedule+"/baselines", fields(append([]string{"name", name}, more...)...))
		return page
	}
	require.Contains(t, take(f.planner, "Too early"), "No task has a date")
	a, b := f.task("A", "duration_days", "3"), f.task("B", "duration_days", "2")
	gone := f.task("C", "duration_days", "1")
	require.Contains(t, f.link(a, b, "FS", "0"), "Link added")
	_, _ = f.planner.tell(f.home+"/milestones", fields("name", "Open", "due_date", "2027-02-01"))
	require.Contains(t, f.plan(b, "duration_days", "2", "milestone_id", f.text(`SELECT id::text FROM project_milestones WHERE project_id=$1`, f.project)), "saved")
	require.NotContains(t, f.planner.do(http.MethodGet, f.schedule, nil, nil).Body.String(), "From baseline")

	page := take(f.planner, "First / Pertama", "once", "one")
	require.Contains(t, page, "Baseline taken")
	require.Contains(t, take(f.planner, "First / Pertama", "once", "one"), "already", "the same form twice")
	require.Contains(t, take(f.planner, " "), "not valid")
	first := f.id(`SELECT id FROM project_baselines WHERE project_id=$1`, f.project)
	path := func(baseline int64) string { return fmt.Sprintf("%s/baselines/%d", f.schedule, baseline) }
	kept := func(baseline int64) string {
		return f.text(`SELECT b::text||(SELECT STRING_AGG(t::text,'' ORDER BY t.task_id) FROM project_baseline_tasks t WHERE t.baseline_id=b.id)||(SELECT STRING_AGG(m::text,'') FROM project_baseline_milestones m WHERE m.baseline_id=b.id) FROM project_baselines b WHERE id=$1`, baseline)
	}
	before := kept(first)
	require.Contains(t, before, "2027-01-11", "three days from Monday 4 without the holiday, and two more, over the weekend")
	require.Contains(t, page, `<span data-verbatim>First / Pertama</span>`)
	require.Regexp(t, `Holidays</span>: 2027-01-05</p>`, page, "only those that counted")
	require.Regexp(t, `Counted from</span>: 2027-01-04</p>`, page)
	require.Contains(t, f.row("B"), " 0", "nothing has moved")

	// The plan goes on: A takes two days longer, C is cancelled, D is new, and the week has another day.
	f.plan(a, "duration_days", "5")
	_, _ = f.planner.tell(fmt.Sprintf("%s/tasks/%d", f.home, gone), fields("code", "C", "name", "Task C", "status", "CANCELLED"))
	f.task("D", "duration_days", "1")
	require.Regexp(t, `A FS \+2$`, f.row("B"))
	require.Regexp(t, `New$`, f.row("D"))
	_, page = f.planner.tell(f.schedule, fields("plan_starts_on", "2027-01-05", "work_days", "6", "work_days", "1", "work_days", "2", "work_days", "3", "work_days", "4", "work_days", "5"))
	require.Regexp(t, `From baseline</span> 1: 2 <span>[^<]*working days later`, page, "until Wed 13, and Saturday counts now")
	require.Equal(t, before, kept(first))
	page = f.planner.do(http.MethodGet, path(first), nil, nil).Body.String()
	require.Regexp(t, `(?s)C — Task C.*Not planned any more`, page)
	require.Regexp(t, `Counted from</span>: 2027-01-04</p>`, page, "the calendar of that day")
	require.NotContains(t, page, "Saturday")
	require.NotContains(t, page, "/activate")

	// Another one does not take its place by itself.
	require.Contains(t, take(f.planner, "Second"), "Baseline taken")
	second := f.id(`SELECT MAX(id) FROM project_baselines WHERE project_id=$1`, f.project)
	active := func() string {
		return f.text(`SELECT STRING_AGG(b.number||COALESCE('<'||r.number||' '||a.reason,''),', ' ORDER BY a.id) FROM project_baseline_activations a JOIN project_baselines b ON b.id=a.baseline_id LEFT JOIN project_baselines r ON r.id=a.replaces_id WHERE a.project_id=$1`, f.project)
	}
	require.Equal(t, "1", active())
	form := fields("reason", "New scope", "replaces_id", fmt.Sprint(first))
	require.Equal(t, http.StatusForbidden, f.planner.do(http.MethodPost, path(second)+"/activate", form, nil).Code)
	f.user("owner", f.company, "projects.schedule.override")
	f.user("reader", f.company, "projects.schedule.view")
	f.user("away", f.other, "projects.schedule.view", "projects.schedule.manage", "projects.schedule.override")
	owner, reader, away := f.signIn("owner"), f.signIn("reader"), f.signIn("away")
	require.Equal(t, http.StatusForbidden, owner.do(http.MethodPost, f.schedule+"/baselines", fields("name", "x"), nil).Code)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, f.schedule+"/baselines", fields("name", "x"), nil).Code)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path(second)+"/activate", form, nil).Code)
	require.Equal(t, http.StatusOK, reader.do(http.MethodGet, path(second), nil, nil).Code)
	require.Equal(t, http.StatusNotFound, away.do(http.MethodGet, path(second), nil, nil).Code)
	require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, path(second)+"/activate", form, nil).Code)
	require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, f.schedule+"/baselines", fields("name", "x"), nil).Code)
	// The address of another project of the company does not open it either.
	other := f.id(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,'Q','Q',$2) RETURNING id`, f.company, f.boss)
	require.Equal(t, http.StatusNotFound, reader.do(http.MethodGet, fmt.Sprintf("/projects/workspace/%d/schedule/baselines/%d", other, second), nil, nil).Code)
	_, page = owner.tell(fmt.Sprintf("/projects/workspace/%d/schedule/baselines/%d/activate", other, second), form)
	require.Contains(t, page, "Not Found", "there is no such page to go back to")
	require.Equal(t, "1", active())

	activate := func(baseline int64, more ...string) string {
		_, page := owner.tell(path(baseline)+"/activate", fields(more...))
		return page
	}
	require.Contains(t, owner.do(http.MethodGet, path(second), nil, nil).Body.String(), "/activate")
	require.Contains(t, activate(second, "reason", " ", "replaces_id", fmt.Sprint(first)), "Enter the reason")
	require.Contains(t, activate(first, "reason", "x", "replaces_id", fmt.Sprint(first)), "active already")
	require.Equal(t, "1", active())
	f.atOnce("owner", path(second)+"/activate", form)
	require.Equal(t, "1, 2<1 New scope", active(), "once, however often it is sent")
	require.Contains(t, activate(first, "reason", "Back", "replaces_id", fmt.Sprint(first)), "has been changed since", "the page showed another one as active")
	page = activate(first, "reason", "Back", "replaces_id", fmt.Sprint(second))
	require.Contains(t, page, "is active now")
	require.Regexp(t, `(?s)in the place of</span> 2 .*Back.*in the place of</span> 1 .*New scope`, page)
	require.Equal(t, "1, 2<1 New scope, 1<2 Back", active())
	require.Equal(t, before, kept(first))
	require.EqualValues(t, 4, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='project' AND entity_id=$1::text AND action IN ('project.baseline_taken','project.baseline_activated')`, fmt.Sprint(f.project)))
}

// TestTheSmallestReleaseHasNoSchedule: it draws the dates that were entered, and leads nowhere else.
func TestTheSmallestReleaseHasNoSchedule(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	_, c := f.everything("boss", company)
	project := f.id(`INSERT INTO projects(company_id,code,name,created_by) SELECT $1,'P','P',MAX(id) FROM users RETURNING id`, company)
	f.exec(`INSERT INTO project_tasks(project_id,code,name,starts_on) VALUES($1,'T','T','2027-01-04')`, project)
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, fmt.Sprintf("/projects/workspace/%d/schedule", project), nil, nil).Code)
	page := c.do(http.MethodGet, fmt.Sprintf("/projects/gantt?project=%d", project), nil, nil).Body.String()
	require.Contains(t, page, "T — T")
	require.NotContains(t, page, "/schedule\"")
}
