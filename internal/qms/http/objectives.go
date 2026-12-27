package qmshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) mountObjectives(r chi.Router) {
	r.Route("/objectives", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSAuditView))
		manages := h.rbac.RequireAny(shared.PermQMSAuditManage)
		r.Get("/", h.listObjectives)
		r.With(manages).Get("/new", h.newObjective)
		r.With(manages).Post("/", h.saveObjective)
		r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { h.objectivePage(w, r, nil, nil) })
		r.With(manages).Get("/{id}/edit", h.editObjective)
		r.With(manages).Post("/{id}/edit", h.saveObjective)
		// The owner of an objective records as well; the service checks who that is.
		r.Post("/{id}/measurements", h.recordMeasurement)
	})
}

func (h *Handler) listObjectives(w http.ResponseWriter, r *http.Request) {
	status := oneOf(r.URL.Query().Get("status"), qms.ObjectiveStates)
	objectives, err := h.service.Objectives(r.Context(), currentCompany(r), status)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/objectives.html", "Sasaran mutu / Quality objectives", map[string]any{"Objectives": objectives, "Status": status, "States": qms.ObjectiveStates, "Manages": h.may(r, shared.PermQMSAuditManage)})
}

// objectivePage shows an objective, with the measurement that somebody typed if it was refused.
func (h *Handler) objectivePage(w http.ResponseWriter, r *http.Request, typed map[string]string, problem error) {
	company := currentCompany(r)
	objective, err := h.service.Objective(r.Context(), company, parseInt64(chi.URLParam(r, "id")))
	if err != nil {
		h.failed(w, r, err, qms.ErrQualityObjectiveNotFound)
		return
	}
	measurements, err := h.service.ObjectiveMeasurements(r.Context(), company, objective.ID)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	if typed == nil {
		typed = map[string]string{"measured_on": shared.BusinessToday().Format(time.DateOnly)}
	}
	manages := h.may(r, shared.PermQMSAuditManage)
	data := map[string]any{"Objective": objective, "Measurements": measurements, "Typed": typed, "Manages": manages, "Today": shared.BusinessToday().Format(time.DateOnly),
		"Records": objective.Status == qms.ObjectiveActive && (manages || objective.OwnerID == currentUser(r))}
	status := http.StatusOK
	if problem != nil {
		h.logger.WarnContext(r.Context(), "quality measurement", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "objective", objective.Name, data)
}

func (h *Handler) recordMeasurement(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	id, manages := parseInt64(chi.URLParam(r, "id")), h.may(r, shared.PermQMSAuditManage)
	typed := map[string]string{"value": r.PostFormValue("value"), "measured_on": r.PostFormValue("measured_on"), "notes": r.PostFormValue("notes")}
	date, err := optionalDate(typed["measured_on"])
	if err == nil {
		err = h.service.RecordMeasurement(shared.OnceOnly(r, "quality measurement"), by(r), manages, id, qms.MeasurementInput{Value: typed["value"], Date: date, Notes: typed["notes"]})
	}
	if errors.Is(err, qms.ErrQualityObjectiveNotFound) && !manages {
		err = qms.ErrNotObjectiveOwner // whatever it is, it is not theirs
	}
	switch {
	case errors.Is(err, qms.ErrQualityObjectiveNotFound):
		http.NotFound(w, r)
	case errors.Is(err, qms.ErrNotObjectiveOwner):
		shared.WriteHTTPError(w, http.StatusForbidden, qms.UserMessage(err))
	case err != nil:
		h.objectivePage(w, r, typed, err)
	default:
		h.redirectWithFlash(w, r, "/qms/objectives/"+strconv.FormatInt(id, 10), "success", "Pengukuran dicatat / The measurement was recorded")
	}
}

func (h *Handler) newObjective(w http.ResponseWriter, r *http.Request) {
	h.objectiveForm(w, r, 0, map[string]string{"kind": "FPY", "good": "above", "frequency": "MONTHLY", "status": qms.ObjectiveActive, "owner_id": strconv.FormatInt(currentUser(r), 10), "starts_on": shared.BusinessToday().Format(time.DateOnly)}, nil)
}

func (h *Handler) editObjective(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	o, err := h.service.Objective(r.Context(), currentCompany(r), id)
	if err != nil {
		h.failed(w, r, err, qms.ErrQualityObjectiveNotFound)
		return
	}
	form := map[string]string{"name": o.Name, "description": o.Description, "kind": o.MetricType, "target": o.Target, "unit": o.Unit, "good": "above", "frequency": o.Frequency, "status": o.Status,
		"owner_id": strconv.FormatInt(o.OwnerID, 10), "starts_on": o.StartDate.Time.Format(time.DateOnly)}
	if o.LowerIsBetter {
		form["good"] = "below"
	}
	if o.EndDate.Valid {
		form["ends_on"] = o.EndDate.Time.Format(time.DateOnly)
	}
	h.objectiveForm(w, r, id, form, nil)
}

// objectiveForm shows the form with what is known or was typed.
func (h *Handler) objectiveForm(w http.ResponseWriter, r *http.Request, id int64, form map[string]string, problem error) {
	lists := choices.NewService(h.pool)
	colleagues, err := lists.Colleagues(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	title, status, kinds := "Sasaran baru / New objective", http.StatusOK, qms.ObjectiveKinds
	if id != 0 {
		title = "Ubah sasaran / Change the objective"
	}
	if kind := form["kind"]; kind != "" && oneOf(kind, kinds) == "" { // of an earlier release
		kinds = append([]string{kind}, kinds...)
	}
	data := map[string]any{"ID": id, "Form": form, "Colleagues": colleagues, "Kinds": kinds, "Frequencies": qms.ObjectiveFrequencies, "States": qms.ObjectiveStates}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "quality objective", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "objective_form", title, data)
}

func (h *Handler) saveObjective(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	owner := parseInt64(r.PostFormValue("owner_id"))
	form := map[string]string{"owner_id": strconv.FormatInt(owner, 10)}
	for _, name := range []string{"name", "description", "kind", "target", "unit", "good", "frequency", "status", "starts_on", "ends_on"} {
		form[name] = strings.TrimSpace(r.PostForm.Get(name))
	}
	saved, err := h.writeObjective(shared.OnceOnly(r, "quality objective"), r, id, owner, form)
	switch {
	case errors.Is(err, qms.ErrQualityObjectiveNotFound):
		http.NotFound(w, r)
	case err != nil:
		h.objectiveForm(w, r, id, form, err)
	default:
		h.redirectWithFlash(w, r, "/qms/objectives/"+strconv.FormatInt(saved, 10), "success", "Sasaran disimpan / The objective was saved")
	}
}

// writeObjective reads the form and saves. An objective of an earlier release keeps its kind, though nobody can choose it.
func (h *Handler) writeObjective(ctx context.Context, r *http.Request, id, owner int64, form map[string]string) (int64, error) {
	kind := oneOf(form["kind"], qms.ObjectiveKinds)
	if id != 0 {
		before, err := h.service.Objective(ctx, currentCompany(r), id)
		if err != nil {
			return 0, err
		}
		if form["kind"] == before.MetricType {
			kind = before.MetricType
		}
	}
	if owner > 0 {
		if err := choices.NewService(h.pool).CheckColleague(ctx, currentCompany(r), &owner); err != nil {
			return 0, err
		}
	}
	starts, err := optionalDate(form["starts_on"])
	ends, err2 := optionalDate(form["ends_on"])
	if err := errors.Join(err, err2); err != nil {
		return 0, err
	}
	in := qms.ObjectiveInput{Name: form["name"], Description: form["description"], Kind: kind, Target: form["target"], LowerIsBetter: form["good"] == "below", Unit: form["unit"], Frequency: form["frequency"], Status: form["status"], OwnerID: owner, EndDate: ends}
	if starts != nil {
		in.StartDate = *starts
	}
	return h.service.SaveObjective(ctx, by(r), id, in)
}
