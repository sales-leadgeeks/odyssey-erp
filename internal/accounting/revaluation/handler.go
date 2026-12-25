package revaluation

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const path = "/accounting/revaluations"

// Handler serves the pages of the revaluation.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	rbac      rbac.Middleware
}

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, rbac rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, rbac: rbac}
}

// MountRoutes registers the pages below path.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.months(w, r, r.URL.Query().Get("month"), nil) })
	r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { h.run(w, r, nil) })
	r.Post("/", h.post)
	r.Post("/{id}/undo", h.undo)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, problem error) {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for revaluations", slog.Any("error", err))
	}
	data["May"] = slices.Contains(granted, shared.PermFinanceFXRevalue)
	status := http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserSafeMessage(problem), http.StatusBadRequest
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, template, view.TemplateData{Title: "Revaluasi valuta asing / Foreign currency revaluation", CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: path, Data: data}, status); err != nil {
		h.logger.Error("render revaluation", slog.Any("error", err))
	}
}

// months lists the months, and shows what a chosen one is worth. chosen is its id.
func (h *Handler) months(w http.ResponseWriter, r *http.Request, chosen string, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	months, err := h.service.Months(r.Context(), company)
	if err != nil {
		h.fail(w, "list months", err)
		return
	}
	data := map[string]any{"Months": months}
	if id, _ := strconv.ParseInt(chosen, 10, 64); id != 0 {
		month, valuation, err := h.service.Preview(r.Context(), company, id)
		if errors.Is(err, ErrNotFound) && problem == nil {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		if err == nil {
			data["Month"], data["Valuation"] = month, valuation
		} else if problem == nil {
			h.logger.Warn("value a month", slog.Any("error", err))
			problem = err // no rate, for instance
		}
	}
	h.render(w, r, "pages/accounting/revaluations.html", data, problem)
}

func (h *Handler) run(w http.ResponseWriter, r *http.Request, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	run, err := h.service.Run(r.Context(), company, id)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.fail(w, "show a revaluation", err)
		return
	}
	h.render(w, r, "pages/accounting/revaluation.html", map[string]any{"Run": run}, problem)
}

func (h *Handler) fail(w http.ResponseWriter, what string, err error) {
	h.logger.Error(what, slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (h *Handler) post(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	month := r.PostFormValue("period_id")
	period, _ := strconv.ParseInt(month, 10, 64)
	id, err := h.service.Post(r.Context(), identity.CompanyID, identity.UserID, period)
	if err != nil {
		h.logger.Warn("post a revaluation", slog.Int64("period", period), slog.Any("error", err))
		h.months(w, r, month, err)
		return
	}
	h.done(w, r, id, "Revaluasi diposting / The revaluation was posted")
}

func (h *Handler) undo(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.Undo(r.Context(), identity.CompanyID, identity.UserID, id, r.PostFormValue("reason")); err != nil {
		h.logger.Warn("undo a revaluation", slog.Int64("run", id), slog.Any("error", err))
		h.run(w, r, err)
		return
	}
	h.done(w, r, id, "Revaluasi dibatalkan / The revaluation was undone")
}

func (h *Handler) done(w http.ResponseWriter, r *http.Request, id int64, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: message})
	}
	http.Redirect(w, r, path+"/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}
