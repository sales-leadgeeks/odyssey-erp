package variance

import (
	"encoding/csv"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// Handler wires variance SSR endpoints.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	jobs      *jobs.Client
}

// NewHandler constructs handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, rbac rbac.Middleware, jobsClient *jobs.Client) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, rbac: rbac, jobs: jobsClient}
}

// MountRoutes registers routes.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Route("/variance", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinancePeriodClose))
		r.Get("/rules", h.listRules)
		r.Post("/rules", h.createRule)
		r.Get("/snapshots", h.listSnapshots)
		r.Post("/snapshots", h.triggerSnapshot)
		r.Get("/snapshots/{id}", h.showSnapshot)
		r.Get("/snapshots/{id}/export", h.exportSnapshot)
	})
}

func (h *Handler) listRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.service.ListRules(r.Context(), sessionCompany(r))
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	periods, err := h.service.ListPeriods(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list periods for variance", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	names, compareWith := h.periodNames(r, periods), map[int64]string{}
	for _, rule := range rules {
		if rule.ComparePeriodID != nil {
			compareWith[rule.ID] = names[*rule.ComparePeriodID]
		}
	}
	h.render(w, r, "pages/variance/rules.html", "Variance Rules", map[string]any{
		"Rules":       rules,
		"CompareWith": compareWith,
		"Periods":     periods,
		"PeriodNames": names,
	}, http.StatusOK)
}

func (h *Handler) createRule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actor := currentUser(r)
	compare := parseOptionalInt(r.PostFormValue("compare_period_id"))
	amount, amountErr := parseThreshold(r.PostFormValue("threshold_amount"))
	percent, percentErr := parseThreshold(r.PostFormValue("threshold_percent"))
	if amountErr != nil || percentErr != nil {
		h.redirectWithFlash(w, r, "/variance/rules", "danger", "Ambang batas harus berupa angka / Thresholds must be numbers")
		return
	}
	input := CreateRuleInput{
		ThresholdAmount:  amount,
		ThresholdPercent: percent,
		CompanyID:        sessionCompany(r),
		Name:             strings.TrimSpace(r.PostFormValue("name")),
		ComparisonType:   RuleComparison(strings.ToUpper(strings.TrimSpace(r.PostFormValue("comparison_type")))),
		BasePeriodID:     parseInt64(r.PostFormValue("base_period_id")),
		ComparePeriodID:  compare,
		ActorID:          actor,
	}
	if _, err := h.service.CreateRule(r.Context(), input); err != nil {
		h.logger.Warn("create variance rule", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/variance/rules", "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/variance/rules", "success", "Rule created")
}

func (h *Handler) listSnapshots(w http.ResponseWriter, r *http.Request) {
	page := parseInt(r.URL.Query().Get("page"), 1)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := r.URL.Query().Get("sort")
	dir := r.URL.Query().Get("dir")

	filters := ListFilters{
		CompanyID: sessionCompany(r),
		Page:      page,
		Limit:     limit,
		SortBy:    sort,
		SortDir:   dir,
	}

	snapshots, total, err := h.service.ListSnapshots(r.Context(), filters)
	if err != nil {
		h.logger.Error("list snapshots", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	rules, err := h.service.ListRules(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list rules", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	periods, err := h.service.ListPeriods(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list periods for variance", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/variance/snapshots.html", "Variance Snapshots", map[string]any{
		"Snapshots":   snapshots,
		"Rules":       rules,
		"Periods":     periods,
		"PeriodNames": h.periodNames(r, periods),
		"Total":       total,
		"Filters":     filters,
	}, http.StatusOK)
}

func (h *Handler) triggerSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	req := SnapshotRequest{
		CompanyID: sessionCompany(r),
		RuleID:    parseInt64(r.PostFormValue("rule_id")),
		PeriodID:  parseInt64(r.PostFormValue("period_id")),
		ActorID:   currentUser(r),
	}
	snapshot, err := h.service.TriggerSnapshot(r.Context(), req)
	if err != nil {
		h.logger.Warn("trigger variance snapshot", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/variance/snapshots", "danger", shared.UserSafeMessage(err))
		return
	}
	if h.jobs != nil {
		if _, err := h.jobs.EnqueueVarianceSnapshot(r.Context(), req.CompanyID, snapshot.ID); err != nil && h.logger != nil {
			h.logger.Warn("enqueue variance snapshot", slog.Any("error", err))
		}
	}
	h.redirectWithFlash(w, r, "/variance/snapshots", "success", "Snapshot queued")
}

func (h *Handler) showSnapshot(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	snapshot, err := h.service.GetSnapshot(r.Context(), sessionCompany(r), id)
	if err != nil {
		if err == ErrSnapshotNotFound {
			http.NotFound(w, r)
			return
		}
		if h.logger != nil {
			h.logger.Error("get variance snapshot", slog.Any("error", err), slog.Int64("id", id))
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	rows, err := h.service.LoadSnapshotPayload(r.Context(), sessionCompany(r), id)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("load variance snapshot payload", slog.Any("error", err), slog.Int64("id", id))
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/variance/snapshot_detail.html", "Variance Snapshot", map[string]any{
		"Snapshot": snapshot,
		"Rows":     rows,
	}, http.StatusOK)
}

func (h *Handler) exportSnapshot(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	rows, err := h.service.LoadSnapshotPayload(r.Context(), sessionCompany(r), id)
	if errors.Is(err, ErrSnapshotNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	if len(rows) == 0 {
		http.Error(w, "snapshot empty", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=variance_snapshot.csv")
	writer := csv.NewWriter(w)
	for _, row := range ExportRows(rows) {
		if err := shared.WriteCSVRow(writer, row...); err != nil {
			break
		}
	}
	writer.Flush()
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tpl, title string, data any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       title,
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, tpl, viewData, status); err != nil {
		if h.logger != nil {
			h.logger.Error("render variance template", slog.Any("error", err))
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func parseInt64(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseOptionalInt(value string) *int64 {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil || v == 0 {
		return nil
	}
	return &v
}

func parseInt(value string, def int) int {
	v, err := strconv.Atoi(value)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

func parseThreshold(raw string) (*float64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	value, err := shared.ParseAmount(raw)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// periodNames names the periods that can be chosen, and those that rules have chosen before.
func (h *Handler) periodNames(r *http.Request, periods []PeriodView) map[int64]string {
	names, err := h.service.PeriodNames(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("names of the periods of variance rules", slog.Any("error", err))
		names = map[int64]string{}
	}
	for _, p := range periods {
		names[p.ID] = p.Name
	}
	return names
}

func sessionCompany(r *http.Request) int64 {
	id, _ := shared.CompanyIDFromContext(r.Context())
	return id
}

func currentUser(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	v, _ := strconv.ParseInt(sess.User(), 10, 64)
	return v
}
