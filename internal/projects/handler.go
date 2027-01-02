package projects

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the pages of projects, and JSON for the older addresses.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	rbac      rbac.Middleware
	templates *view.Engine
	csrf      *shared.CSRFManager
}

// NewHandler builds the handler.
func NewHandler(logger *slog.Logger, service *Service, middleware rbac.Middleware, templates *view.Engine, csrf *shared.CSRFManager) *Handler {
	return &Handler{logger: logger, service: service, rbac: middleware, templates: templates, csrf: csrf}
}

// MountRoutes registers the routes below /projects.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsView, shared.PermProjectsManage))
		r.Get("/gantt", h.gantt)
		r.Get("/workspace", h.list)
		r.Get("/workspace/{id}", h.project)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsManage))
		// JSON
		r.Post("/", h.createJSON)
		r.Post("/{id}/tasks", h.createTaskJSON)
		r.Post("/{id}/milestones", h.createMilestoneJSON)
		r.Post("/{id}/resources", h.allocateResourceJSON)
		r.Post("/{id}/expenses", h.submitExpenseJSON)
		r.Post("/timesheets", h.createHoursJSON)
		for _, action := range []string{"submit", "approve", "reject", "lock"} {
			r.Post("/timesheets/{id}/"+action, h.moveJSON(action))
		}
		// Pages
		r.Post("/workspace", h.create)
		r.Post("/workspace/{id}", h.update)
		r.Post("/workspace/{id}/status", h.setStatus)
		r.Post("/workspace/{id}/tasks", h.saveTask)
		r.Get("/workspace/{id}/tasks/{taskID}", h.task)
		r.Post("/workspace/{id}/tasks/{taskID}", h.saveTask)
		r.Post("/workspace/{id}/members", h.setMember)
		r.Post("/workspace/{id}/members/{memberID}/remove", h.removeMember)
		r.Post("/workspace/{id}/milestones", h.addMilestone)
		r.Post("/workspace/{id}/milestones/{milestoneID}", h.setMilestone)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsScheduleView, shared.PermProjectsScheduleManage, shared.PermProjectsScheduleOverride))
		r.Get("/workspace/{id}/schedule", h.timetable)
		r.Get("/workspace/{id}/schedule/baselines/{baseID}", h.baseline)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsScheduleManage))
		r.Post("/workspace/{id}/schedule", h.setCalendar)
		r.Get("/workspace/{id}/schedule/tasks/{taskID}", h.planPage)
		r.Post("/workspace/{id}/schedule/tasks/{taskID}", h.planTask)
		r.Post("/workspace/{id}/schedule/tasks/{taskID}/links", h.addLink)
		r.Post("/workspace/{id}/schedule/links/{linkID}/remove", h.removeLink)
		r.Post("/workspace/{id}/schedule/baselines", h.takeBaseline)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsScheduleOverride))
		r.Post("/workspace/{id}/schedule/baselines/{baseID}/activate", h.activateBaseline)
	})
	// Whoever is the manager of a project decides about its hours, see decides.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsManage, shared.PermProjectsTime, shared.PermProjectsView))
		r.Get("/hours/decisions", h.decisions)
		r.Post("/hours/decisions", h.decide)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProjectsTime))
		r.Get("/hours", h.hours)
		r.Post("/hours", h.saveHours)
		r.Post("/hours/submit", h.submitHours)
		r.Get("/hours/{sheetID}", h.hours)
		r.Post("/hours/{sheetID}", h.saveHours)
		r.Post("/hours/{sheetID}/remove", h.removeHours)
	})
}

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

// decider is the actor, with what they may do about hours.
func (h *Handler) decider(r *http.Request) Actor {
	actor := actorOf(r)
	actor.Manages = h.manages(r)
	return actor
}

func pathID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id
}

func optionalID(text string) *int64 {
	if id, err := strconv.ParseInt(text, 10, 64); err == nil && id > 0 {
		return &id
	}
	return nil
}

func pageOf(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return min(max(page, 1), 100000)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.Render(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}); err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "projects", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page with what happened.
func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, path, success string, err error) {
	message := shared.FlashMessage{Kind: "success", Message: success}
	if err != nil {
		h.logger.WarnContext(r.Context(), "projects: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserSafeMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *Handler) manages(r *http.Request) bool { return h.may(r, shared.PermProjectsManage) }

func (h *Handler) may(r *http.Request, permissions ...string) bool {
	granted, err := h.rbac.Granted(r)
	return err == nil && slices.ContainsFunc(permissions, func(permission string) bool { return slices.Contains(granted, permission) })
}

// ---------------------------------------------------------------- pages

func projectPath(id int64) string { return "/projects/workspace/" + strconv.FormatInt(id, 10) }

var statuses = []string{StatusDraft, StatusOpen, StatusOnHold, StatusCompleted, StatusCancelled}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	actor, query := actorOf(r), r.URL.Query()
	page := pageOf(r)
	projects, more, err := h.service.List(r.Context(), actor.CompanyID, query.Get("status"), query.Get("q"), page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Projects": projects, "Statuses": statuses, "Status": query.Get("status"), "Search": query.Get("q"), "Page": page, "Manage": h.manages(r)}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	if h.manages(r) {
		if data["People"], err = h.service.People(r.Context(), actor.CompanyID); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.render(w, r, "pages/projects/list.html", "Proyek / Projects", data)
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	project, err := h.service.Create(r.Context(), actorOf(r), Project{Code: r.PostFormValue("code"), Name: r.PostFormValue("name"), Currency: r.PostFormValue("currency"), Status: r.PostFormValue("status"), ManagerID: optionalID(r.PostFormValue("manager_id"))})
	path := "/projects/workspace"
	if err == nil {
		path = projectPath(project.ID)
	}
	h.outcome(w, r, path, "Proyek dibuat / Project created", err)
}

func (h *Handler) project(w http.ResponseWriter, r *http.Request) {
	ctx, company, id := r.Context(), actorOf(r).CompanyID, pathID(r, "id")
	project, err := h.service.Get(ctx, company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Project": project, "Next": Next(project.Status), "Ended": ended(project.Status), "Manage": h.manages(r), "TaskStatuses": TaskStatuses, "Schedule": h.seesSchedule(r)}
	load := func(name string, get func() (any, error)) {
		if err == nil {
			data[name], err = get()
		}
	}
	load("Tasks", func() (any, error) { return h.service.Tasks(ctx, company, id) })
	load("Members", func() (any, error) { return h.service.Members(ctx, company, id) })
	load("Milestones", func() (any, error) { return h.service.Milestones(ctx, company, id) })
	load("Totals", func() (any, error) { return h.service.Summary(ctx, company, id) })
	load("People", func() (any, error) { return h.service.People(ctx, company) })
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/projects/project.html", project.Code+" "+project.Name, data)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id"), shared.StillAsSeen(r.Context())
	if err == nil {
		err = h.service.Update(r.Context(), actorOf(r), id, r.PostFormValue("name"), optionalID(r.PostFormValue("manager_id")))
	}
	h.outcome(w, r, projectPath(id), "Proyek disimpan / Project saved", err)
}

func (h *Handler) setStatus(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	h.outcome(w, r, projectPath(id), "Status proyek diubah / Project status changed", h.service.SetStatus(r.Context(), actorOf(r), id, r.PostFormValue("status"), r.PostFormValue("reason")))
}

func (h *Handler) task(w http.ResponseWriter, r *http.Request) {
	ctx, company, id := r.Context(), actorOf(r).CompanyID, pathID(r, "id")
	project, err := h.service.Get(ctx, company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	tasks, err := h.service.Tasks(ctx, company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	members, err := h.service.Members(ctx, company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	for _, task := range tasks {
		if task.ID == pathID(r, "taskID") {
			h.render(w, r, "pages/projects/task.html", task.Code+" "+task.Name, map[string]any{"Project": project, "Task": task, "Members": members, "TaskStatuses": TaskStatuses, "Ended": ended(project.Status)})
			return
		}
	}
	h.fail(w, r, ErrNotFound)
}

func (h *Handler) saveTask(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id"), shared.StillAsSeen(r.Context())
	if err == nil {
		var duration *string
		if text := r.PostFormValue("duration_days"); r.PostForm.Has("duration_days") {
			duration = &text
		}
		_, err = h.service.SaveTask(r.Context(), actorOf(r), id, pathID(r, "taskID"), TaskEntry{Code: r.PostFormValue("code"), Name: r.PostFormValue("name"), Status: r.PostFormValue("status"),
			Assignee: optionalID(r.PostFormValue("assignee_id")), Starts: r.PostFormValue("starts_on"), Ends: r.PostFormValue("ends_on"), Duration: duration, Estimate: r.PostFormValue("estimated_hours")})
	}
	path := projectPath(id)
	if err != nil && pathID(r, "taskID") != 0 {
		path = r.URL.Path
	}
	h.outcome(w, r, path, "Tugas disimpan / Task saved", err)
}

func (h *Handler) setMember(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	user, _ := strconv.ParseInt(r.PostFormValue("user_id"), 10, 64)
	h.outcome(w, r, projectPath(id), "Anggota disimpan / Member saved", h.service.SetMember(r.Context(), actorOf(r), id, user, r.PostFormValue("rate")))
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	h.outcome(w, r, projectPath(id), "Anggota dikeluarkan / Member removed", h.service.RemoveMember(r.Context(), actorOf(r), id, pathID(r, "memberID")))
}

func (h *Handler) addMilestone(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	_, err := h.service.CreateMilestone(r.Context(), actorOf(r), Milestone{ProjectID: id, Name: r.PostFormValue("name"), DueDate: r.PostFormValue("due_date")})
	h.outcome(w, r, projectPath(id), "Tonggak ditambahkan / Milestone added", err)
}

func (h *Handler) setMilestone(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	h.outcome(w, r, projectPath(id), "Tonggak disimpan / Milestone saved", h.service.SetMilestone(r.Context(), actorOf(r), id, pathID(r, "milestoneID"), r.PostFormValue("status")))
}

func (h *Handler) gantt(w http.ResponseWriter, r *http.Request) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	projects, _, err := h.service.List(ctx, company, "", "", 1)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Projects": projects, "Calculated": h.seesSchedule(r)}
	id, _ := strconv.ParseInt(r.URL.Query().Get("project"), 10, 64)
	if id == 0 && len(projects) > 0 {
		id = projects[0].ID
	}
	if id != 0 {
		project, err := h.service.Get(ctx, company, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		tasks, err := h.service.Tasks(ctx, company, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		milestones, err := h.service.Milestones(ctx, company, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data["Project"], data["Schedule"] = project, Plan(tasks, milestones, shared.BusinessToday())
	}
	h.render(w, r, "pages/projects/gantt.html", "Jadwal proyek / Project schedule", data)
}

func (h *Handler) hours(w http.ResponseWriter, r *http.Request) {
	ctx, actor, page := r.Context(), actorOf(r), pageOf(r)
	sheets, more, err := h.service.OwnHours(ctx, actor, page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	choices, err := h.service.Choices(ctx, actor)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	entry := Timesheet{WorkDate: time.Now().Format(time.DateOnly), Billable: true}
	if id := pathID(r, "sheetID"); id != 0 {
		if entry, err = sheet(ctx, h.service.pool, actor.CompanyID, id); err == nil && (entry.EmployeeID != actor.UserID || entry.Status != "DRAFT" && entry.Status != "REJECTED") {
			err = ErrNotFound
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
	}
	mayDecide, err := h.service.Decides(ctx, h.decider(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Sheets": sheets, "Choices": choices, "Entry": entry, "Page": page, "Decides": mayDecide}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	h.render(w, r, "pages/projects/hours.html", "Jam kerja saya / My hours", data)
}

func (h *Handler) saveHours(w http.ResponseWriter, r *http.Request) {
	task, _ := strconv.ParseInt(r.PostFormValue("task_id"), 10, 64)
	_, err := h.service.SaveHours(r.Context(), actorOf(r), Timesheet{ID: pathID(r, "sheetID"), TaskID: task, WorkDate: r.PostFormValue("work_date"), Hours: json.Number(r.PostFormValue("hours")), Description: r.PostFormValue("description"), Billable: r.PostFormValue("billable") != ""})
	path := "/projects/hours"
	if err != nil {
		path = r.URL.Path
	}
	h.outcome(w, r, path, "Jam kerja disimpan sebagai draf / Hours saved as a draft", err)
}

func (h *Handler) removeHours(w http.ResponseWriter, r *http.Request) {
	h.outcome(w, r, "/projects/hours", "Jam kerja dihapus / Hours removed", h.service.RemoveHours(r.Context(), actorOf(r), pathID(r, "sheetID")))
}

func chosen(r *http.Request) []int64 {
	_ = r.ParseForm()
	var ids []int64
	for _, text := range r.PostForm["sheet"] {
		if id := optionalID(text); id != nil {
			ids = append(ids, *id)
		}
	}
	return ids
}

func (h *Handler) submitHours(w http.ResponseWriter, r *http.Request) {
	_, err := h.service.Move(r.Context(), actorOf(r), "submit", "", chosen(r), "")
	h.outcome(w, r, "/projects/hours", "Jam kerja diajukan / Hours submitted", err)
}

func (h *Handler) decisions(w http.ResponseWriter, r *http.Request) {
	status := strings.ToUpper(r.URL.Query().Get("status"))
	if status != "APPROVED" && status != "DRAFT" {
		status = "SUBMITTED"
	}
	actor, all := h.decider(r), r.URL.Query().Get("all") != ""
	sheets, more, err := h.service.HoursIn(r.Context(), actor, status, all)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	mine := slices.ContainsFunc(sheets, func(sheet Timesheet) bool { return sheet.Mine })
	h.render(w, r, "pages/projects/decisions.html", "Persetujuan jam kerja / Approve hours", map[string]any{"Sheets": sheets, "Mine": mine, "Status": status, "More": more, "All": all, "Manage": actor.Manages})
}

func (h *Handler) decide(w http.ResponseWriter, r *http.Request) {
	ids := chosen(r)
	action, status := r.PostFormValue("action"), r.PostFormValue("status")
	messages := map[string]string{"approve": "Jam kerja disetujui / Hours approved", "reject": "Jam kerja ditolak / Hours rejected", "lock": "Jam kerja dikunci / Hours locked"}
	err := ErrInvalid
	if messages[action] != "" {
		_, err = h.service.Move(r.Context(), h.decider(r), action, status, ids, r.PostFormValue("note"))
	}
	path := "/projects/hours/decisions"
	if status == "APPROVED" || status == "DRAFT" {
		path += "?status=" + status
	}
	h.outcome(w, r, path, messages[action], err)
}

// ---------------------------------------------------------------- JSON

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return false
	}
	return true
}

func answer(w http.ResponseWriter, status int, v any, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case errors.Is(err, ErrOwnHours), errors.Is(err, ErrApprover):
		shared.WriteErrorStatus(w, http.StatusForbidden, err)
	case err != nil:
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
	default:
		shared.JSONResponse(w, status, v)
	}
}

func (h *Handler) createJSON(w http.ResponseWriter, r *http.Request) {
	var in Project
	if !decode(w, r, &in) {
		return
	}
	in.Status = ""
	created, err := h.service.Create(r.Context(), actorOf(r), in)
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) createTaskJSON(w http.ResponseWriter, r *http.Request) {
	var in struct{ Code, Name string }
	if !decode(w, r, &in) {
		return
	}
	created, err := h.service.SaveTask(r.Context(), actorOf(r), pathID(r, "id"), 0, TaskEntry{Code: in.Code, Name: in.Name})
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) createMilestoneJSON(w http.ResponseWriter, r *http.Request) {
	var in Milestone
	if !decode(w, r, &in) {
		return
	}
	in.ProjectID = pathID(r, "id") // the address names the project, not the body
	created, err := h.service.CreateMilestone(r.Context(), actorOf(r), in)
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) allocateResourceJSON(w http.ResponseWriter, r *http.Request) {
	var in ResourceAllocation
	if !decode(w, r, &in) {
		return
	}
	in.ProjectID = pathID(r, "id")
	created, err := h.service.AllocateResource(r.Context(), actorOf(r), in)
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) submitExpenseJSON(w http.ResponseWriter, r *http.Request) {
	var in ProjectExpense
	if !decode(w, r, &in) {
		return
	}
	in.ProjectID = pathID(r, "id")
	created, err := h.service.SubmitExpense(r.Context(), actorOf(r), in)
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) createHoursJSON(w http.ResponseWriter, r *http.Request) {
	var in Timesheet
	if !decode(w, r, &in) {
		return
	}
	in.ID = 0
	created, err := h.service.SaveHours(r.Context(), actorOf(r), in)
	answer(w, http.StatusCreated, created, err)
}

func (h *Handler) moveJSON(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Note string }
		if r.ContentLength > 0 && !decode(w, r, &in) {
			return
		}
		moved, err := h.move(r.Context(), h.decider(r), action, pathID(r, "id"), in.Note)
		answer(w, http.StatusOK, moved, err)
	}
}

func (h *Handler) move(ctx context.Context, actor Actor, action string, id int64, note string) (Timesheet, error) {
	if action == "reject" && note == "" {
		note = "-" // the older address has no place for one
	}
	moved, err := h.service.Move(ctx, actor, action, "", []int64{id}, note)
	if err != nil {
		return Timesheet{}, err
	}
	return moved[0], nil
}
