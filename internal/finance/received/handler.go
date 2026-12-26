package received

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the page.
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

// MountRoutes registers the routes below Path.
func (h *Handler) MountRoutes(r chi.Router) {
	r.With(h.rbac.RequireAny(shared.PermFinanceAPView)).Get("/", h.show)
	r.With(h.rbac.RequireAll(shared.PermFinanceAPView, shared.PermFinanceGLEdit)).Post("/clear", h.clear)
	r.With(h.rbac.RequireAll(shared.PermFinanceAPView, shared.PermFinanceGLEdit)).Post("/clearings/{id}/undo", h.undo)
}

func (h *Handler) show(w http.ResponseWriter, r *http.Request) { h.page(w, r, nil) }

// page shows the orders. After a mistake it has what was chosen.
func (h *Handler) page(w http.ResponseWriter, r *http.Request, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	overview, err := h.service.Overview(r.Context(), company, r.FormValue("q"))
	if err != nil {
		h.logger.Error("goods received and not invoiced", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for goods received and not invoiced", slog.Any("error", err))
	}
	form := struct {
		Day, Reason string
		NoInvoice   bool
		Chosen      map[string]bool
	}{Day: shared.BusinessToday().Format(time.DateOnly), Chosen: map[string]bool{}}
	data, status := map[string]any{"Overview": overview, "May": slices.Contains(granted, shared.PermFinanceGLEdit), "Search": r.FormValue("q")}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserMessage(problem), http.StatusUnprocessableEntity
		form.Day, form.Reason, form.NoInvoice = r.PostFormValue("day"), r.PostFormValue("reason"), r.PostForm.Has("no_invoice")
		for _, key := range r.PostForm["order"] {
			form.Chosen[key] = true
		}
	}
	data["Form"] = form
	sess := shared.SessionFromContext(r.Context())
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, "pages/finance/received.html", view.TemplateData{Title: "Barang diterima belum ditagih / Goods received not invoiced", CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: Path, Data: data}, status); err != nil {
		h.logger.Error("render goods received and not invoiced", slog.Any("error", err))
	}
}

func (h *Handler) clear(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	day, err := time.Parse(time.DateOnly, r.PostFormValue("day"))
	if err != nil {
		h.page(w, r, shared.NewValidationError("", "Isi tanggalnya / Enter the day"))
		return
	}
	cleared, err := h.service.Clear(shared.OnceOnly(r, "clear received"), identity.CompanyID, identity.UserID, r.PostForm["order"], day, r.PostFormValue("reason"), r.PostForm.Has("no_invoice"))
	if err != nil {
		h.logger.Warn("clear goods received and not invoiced", slog.Int64("company_id", identity.CompanyID), slog.Any("error", err))
		h.page(w, r, err)
		return
	}
	h.done(w, r, "success", fmt.Sprintf("%d pesanan dibersihkan / %d orders cleared", cleared, cleared))
}

func (h *Handler) undo(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := h.service.Undo(r.Context(), identity.CompanyID, identity.UserID, id, r.PostFormValue("reason"))
	switch {
	case errors.Is(err, ErrNotFound):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case err != nil:
		h.logger.Warn("undo clearing", slog.Int64("clearing", id), slog.Any("error", err))
		h.done(w, r, "danger", shared.UserMessage(err))
	default:
		h.done(w, r, "success", "Pembersihan dibatalkan / The clearing was taken back")
	}
}

func (h *Handler) done(w http.ResponseWriter, r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, Path, http.StatusSeeOther)
}
