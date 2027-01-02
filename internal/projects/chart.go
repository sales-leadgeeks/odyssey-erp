package projects

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Row is a task on the page of the schedule. Places are parts of a thousand of the whole length, as in Bar.
type Row struct {
	Planned
	Waits         []Wait
	Conflict      bool
	Place, Length int
	Spare         int    // the length of the float behind it
	Was           *Moved // in the active baseline
	WasPlace      int
	WasLength     int
}

// Wait is what a task waits for, by the name of the other.
type Wait struct {
	Link
	Code, Name string
}

// Point is a milestone on the page of the schedule.
type Point struct {
	Expected
	Conflict       bool
	Place, OnPlace int    // when it is due, and expected; -1 without a date
	Was            *Moved // in the active baseline
	WasPlace       int
}

// Chart is a timetable as a page shows it.
type Chart struct {
	Timetable
	Schedule
	Rows     []Row
	Points   []Point
	Critical int
}

// waits lists what each task waits for.
func (in Basis) waits() map[int64][]Wait {
	names := map[int64]Task{}
	for _, task := range in.Tasks {
		names[task.ID] = task
	}
	waits := map[int64][]Wait{}
	for _, link := range in.Links {
		waits[link.After] = append(waits[link.After], Wait{link, names[link.Before].Code, names[link.Before].Name})
	}
	return waits
}

// draw places a timetable between its first and its last day, with the active baseline if there is one.
func draw(table Timetable, in Basis, active *Comparison) Chart {
	chart := Chart{Timetable: table}
	include := func(dates ...*time.Time) {
		for _, date := range dates {
			if date == nil {
				continue
			}
			if chart.Schedule.From.IsZero() || date.Before(chart.Schedule.From) {
				chart.Schedule.From = *date
			}
			if date.After(chart.Until) {
				chart.Until = *date
			}
		}
	}
	for _, task := range table.Tasks {
		include(&task.From, &task.Until, &task.LateUntil)
	}
	for _, milestone := range table.Milestones {
		include(milestone.Due, milestone.On)
	}
	tasks, milestones := map[int64]*Moved{}, map[int64]*Moved{}
	if active != nil {
		for i, was := range active.Tasks {
			include(was.From, was.Until)
			tasks[was.ID] = &active.Tasks[i]
		}
		for i, was := range active.Milestones {
			include(was.Until)
			milestones[was.ID] = &active.Milestones[i]
		}
	}
	if chart.Schedule.From.IsZero() {
		return chart
	}
	place := chart.frame(in.Today)
	waits := in.waits()
	wrong, missed := map[int64]bool{}, map[int64]bool{} // tasks and milestones
	for _, conflict := range table.Conflicts {
		if conflict.Milestone != nil {
			missed[conflict.Milestone.ID] = true
		} else {
			wrong[conflict.Task.ID] = true
		}
	}
	for _, task := range table.Tasks {
		row := Row{Planned: task, Waits: waits[task.ID], Conflict: wrong[task.ID], Place: place(task.From)}
		row.Length = max(place(task.Until.Add(day24))-row.Place, 4)
		if !task.Over && task.Float > 0 {
			row.Spare = max(place(task.LateUntil.Add(day24))-row.Place-row.Length, 0)
		}
		if was := tasks[task.ID]; was != nil {
			row.Was = was
			if was.From != nil {
				row.WasPlace = place(*was.From)
				row.WasLength = max(place(was.Until.Add(day24))-row.WasPlace, 4)
			}
		}
		if task.Critical {
			chart.Critical++
		}
		chart.Rows = append(chart.Rows, row)
	}
	for _, milestone := range table.Milestones {
		point := Point{Expected: milestone, Conflict: missed[milestone.ID], Place: -1, OnPlace: -1}
		if milestone.Due != nil {
			point.Place = place(*milestone.Due)
		}
		if milestone.On != nil {
			point.OnPlace = place(*milestone.On)
		}
		if was := milestones[milestone.ID]; was != nil && was.Until != nil {
			point.Was, point.WasPlace = was, place(*was.Until)
		}
		chart.Points = append(chart.Points, point)
	}
	return chart
}

// seesSchedule says whether somebody may open the calculated schedule.
func (h *Handler) seesSchedule(r *http.Request) bool {
	return h.may(r, shared.PermProjectsScheduleView, shared.PermProjectsScheduleManage, shared.PermProjectsScheduleOverride)
}

func schedulePath(id int64) string { return projectPath(id) + "/schedule" }

func planPath(project, task int64) string {
	return schedulePath(project) + "/tasks/" + strconv.FormatInt(task, 10)
}

// planned reads a project with its timetable. It has answered when ok is false.
func (h *Handler) planned(w http.ResponseWriter, r *http.Request) (project Project, table Timetable, in Basis, ok bool) {
	ctx, company, id := r.Context(), actorOf(r).CompanyID, pathID(r, "id")
	project, err := h.service.Get(ctx, company, id)
	if err == nil {
		table, in, err = h.service.Timetable(ctx, company, id)
	}
	if err != nil {
		h.fail(w, r, err)
	}
	return project, table, in, err == nil
}

// weekday is a day of the week in a form.
type weekday struct {
	Day    int16 // 1 is Monday
	Name   int16 // as partials/mrp/weekday.html has it: 0 is Sunday
	Chosen bool
}

func week(workDays []int16) []weekday {
	var days []weekday
	for day := range int16(7) {
		days = append(days, weekday{day + 1, (day + 1) % 7, slices.Contains(workDays, day+1)})
	}
	return days
}

func (h *Handler) timetable(w http.ResponseWriter, r *http.Request) {
	project, table, in, ok := h.planned(w, r)
	if !ok {
		return
	}
	baselines, active, err := h.baselines(r, table, in)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/projects/schedule.html", "Jadwal / Schedule "+project.Code, map[string]any{"Project": project, "Chart": draw(table, in, active), "Baselines": baselines, "Active": active, "StartsOn": in.StartsOn, "Week": week(in.WorkDays),
		"Plans": h.may(r, shared.PermProjectsScheduleManage), "Opens": h.may(r, shared.PermProjectsView, shared.PermProjectsManage), "Ended": ended(project.Status)})
}

func (h *Handler) setCalendar(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id"), shared.StillAsSeen(r.Context())
	if err == nil {
		var days []int16
		_ = r.ParseForm()
		for _, text := range r.PostForm["work_days"] {
			day, _ := strconv.ParseInt(text, 10, 16)
			days = append(days, int16(day))
		}
		err = h.service.SetCalendar(r.Context(), actorOf(r), id, days, r.PostFormValue("plan_starts_on"))
	}
	h.outcome(w, r, schedulePath(id), "Kalender proyek disimpan / Calendar of the project saved", err)
}

func (h *Handler) planPage(w http.ResponseWriter, r *http.Request) {
	project, table, in, ok := h.planned(w, r)
	if !ok {
		return
	}
	id := pathID(r, "taskID")
	i := slices.IndexFunc(in.Tasks, func(task Task) bool { return task.ID == id })
	if i < 0 {
		h.fail(w, r, ErrNotFound)
		return
	}
	task := in.Tasks[i]
	data := map[string]any{"Project": project, "Task": task, "Waits": in.waits()[id], "Tasks": in.Tasks, "Milestones": in.Milestones, "Kinds": Kinds, "Ended": ended(project.Status)}
	if i := slices.IndexFunc(table.Tasks, func(task Planned) bool { return task.ID == id }); i >= 0 {
		data["Planned"] = table.Tasks[i]
	}
	data["Conflicts"] = slices.DeleteFunc(slices.Clone(table.Conflicts), func(c Conflict) bool { return c.Milestone != nil || c.Task.ID != id })
	h.render(w, r, "pages/projects/schedule_task.html", task.Code+" "+task.Name, data)
}

func (h *Handler) planTask(w http.ResponseWriter, r *http.Request) {
	err := shared.StillAsSeen(r.Context())
	if err == nil {
		err = h.service.PlanTask(r.Context(), actorOf(r), pathID(r, "id"), pathID(r, "taskID"), PlanEntry{Starts: r.PostFormValue("starts_on"), Ends: r.PostFormValue("ends_on"), Duration: r.PostFormValue("duration_days"),
			Milestone: optionalID(r.PostFormValue("milestone_id")), Started: r.PostFormValue("started_on"), Finished: r.PostFormValue("finished_on")})
	}
	h.outcome(w, r, planPath(pathID(r, "id"), pathID(r, "taskID")), "Rencana tugas disimpan / Plan of the task saved", err)
}

func (h *Handler) addLink(w http.ResponseWriter, r *http.Request) {
	before := optionalID(r.PostFormValue("before_id"))
	lag, err := 0, error(nil)
	if text := r.PostFormValue("lag_days"); text != "" {
		lag, err = strconv.Atoi(text)
	}
	if before == nil || err != nil {
		err = ErrInvalid
	} else {
		err = h.service.AddLink(r.Context(), actorOf(r), pathID(r, "id"), Link{Before: *before, After: pathID(r, "taskID"), Kind: r.PostFormValue("kind"), Lag: lag})
	}
	h.outcome(w, r, planPath(pathID(r, "id"), pathID(r, "taskID")), "Hubungan ditambahkan / Link added", err)
}

func (h *Handler) removeLink(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	task, err := h.service.RemoveLink(r.Context(), actorOf(r), id, pathID(r, "linkID"))
	path := schedulePath(id)
	if err == nil {
		path = planPath(id, task)
	}
	h.outcome(w, r, path, "Hubungan dihapus / Link removed", err)
}

// baselines lists the baselines of a project, and holds the active one against the timetable.
func (h *Handler) baselines(r *http.Request, table Timetable, in Basis) ([]Baseline, *Comparison, error) {
	company := actorOf(r).CompanyID
	list, err := h.service.Baselines(r.Context(), company, pathID(r, "id"))
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(list, func(b Baseline) bool { return b.Active })
	if i < 0 {
		return list, nil, nil
	}
	active, err := h.service.Compare(r.Context(), company, list[i], table, in)
	return list, &active, err
}

func baselinePath(project, baseline int64) string {
	return schedulePath(project) + "/baselines/" + strconv.FormatInt(baseline, 10)
}

func (h *Handler) baseline(w http.ResponseWriter, r *http.Request) {
	project, table, in, ok := h.planned(w, r)
	if !ok {
		return
	}
	ctx, company := r.Context(), actorOf(r).CompanyID
	list, err := h.service.Baselines(ctx, company, project.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	i := slices.IndexFunc(list, func(b Baseline) bool { return b.ID == pathID(r, "baseID") })
	if i < 0 {
		h.fail(w, r, ErrNotFound)
		return
	}
	shown, err := h.service.Compare(ctx, company, list[i], table, in)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	history, err := h.service.Activations(ctx, company, project.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Project": project, "Baseline": shown, "Ends": table.Ends, "Week": week(shown.WorkDays), "History": history, "Replaces": h.may(r, shared.PermProjectsScheduleOverride) && !ended(project.Status)}
	if i := slices.IndexFunc(list, func(b Baseline) bool { return b.Active }); i >= 0 {
		data["Active"] = list[i]
	}
	h.render(w, r, "pages/projects/baseline.html", "Rencana acuan / Baseline "+strconv.Itoa(shown.Number), data)
}

func (h *Handler) takeBaseline(w http.ResponseWriter, r *http.Request) {
	id, name := pathID(r, "id"), r.PostFormValue("name")
	baseline, err := h.service.TakeBaseline(shared.OnceOnly(r, "project baseline"), actorOf(r), id, name)
	path := schedulePath(id)
	if err == nil {
		path = baselinePath(id, baseline)
	}
	h.outcome(w, r, path, "Rencana acuan disimpan / Baseline taken", err)
}

func (h *Handler) activateBaseline(w http.ResponseWriter, r *http.Request) {
	id, baseline := pathID(r, "id"), pathID(r, "baseID")
	seen, _ := strconv.ParseInt(r.PostFormValue("replaces_id"), 10, 64)
	h.outcome(w, r, baselinePath(id, baseline), "Rencana acuan ini sekarang berlaku / This baseline is active now", h.service.ActivateBaseline(r.Context(), actorOf(r), id, baseline, seen, r.PostFormValue("reason")))
}
