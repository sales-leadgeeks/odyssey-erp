package credits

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

// Handler serves the pages of unused money.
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

// rights are those that see and use the money of a side: the same as for its payments.
var rights = map[Side]struct{ view, use string }{
	Receivable: {shared.PermFinanceARView, shared.PermFinanceAREdit},
	Payable:    {shared.PermFinanceAPView, shared.PermFinanceAPPayment},
}

// MountRoutes registers the pages of both sides.
func (h *Handler) MountRoutes(r chi.Router) {
	for side, right := range rights {
		r.Route("/finance/"+string(side)+"/credits", func(r chi.Router) {
			r.Group(func(r chi.Router) {
				r.Use(h.rbac.RequireAny(right.view))
				r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.list(w, r, side) })
				r.Get("/{id}", func(w http.ResponseWriter, r *http.Request) { h.page(w, r, side, nil) })
			})
			r.Group(func(r chi.Router) {
				r.Use(h.rbac.RequireAll(right.use))
				r.Post("/{id}/settle", h.act(side, "Dana dipakai untuk faktur / The money was used for the invoice", func(r *http.Request, company, user, id int64) error {
					invoice, _ := strconv.ParseInt(r.PostFormValue("invoice_id"), 10, 64)
					return h.service.Settle(r.Context(), side, company, user, id, invoice, r.PostFormValue("amount"))
				}))
				r.Post("/{id}/refund", h.act(side, "Pengembalian dana dicatat / The refund was recorded", func(r *http.Request, company, user, id int64) error {
					day, err := shared.DayOr(r.PostFormValue("day"), shared.BusinessToday())
					if err != nil {
						return err
					}
					bank, _ := strconv.ParseInt(r.PostFormValue("bank_account_id"), 10, 64)
					return h.service.Refund(r.Context(), side, company, user, id, r.PostFormValue("amount"), day, r.PostFormValue("note"), bank)
				}))
				r.Post("/{id}/refunds/{refundID}/reverse", h.act(side, "Pengembalian dana dibatalkan / The refund was taken back", func(r *http.Request, company, user, id int64) error {
					refund, _ := strconv.ParseInt(chi.URLParam(r, "refundID"), 10, 64)
					return h.service.TakeBack(r.Context(), side, company, user, id, refund, r.PostFormValue("note"))
				}))
			})
		})
	}
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, side Side, data map[string]any, status int) {
	data["Side"] = string(side)
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, template, view.TemplateData{Title: "Dana yang belum dipakai / Unused money", CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: "/finance/" + string(side) + "/payments", Data: data}, status); err != nil {
		h.logger.Error("render unused money", slog.Any("error", err))
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request, side Side) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	credits, err := h.service.List(r.Context(), side, company)
	if err != nil {
		h.logger.Error("list unused money", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "pages/finance/credits.html", side, map[string]any{"Credits": credits}, http.StatusOK)
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, side Side, problem error) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	detail, err := h.service.Detail(r.Context(), side, company, id)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("show unused money", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for unused money", slog.Any("error", err))
	}
	data, status := map[string]any{"Credit": detail, "Uses": slices.Contains(granted, rights[side].use), "Form": r.PostForm, "Today": shared.BusinessToday().Format("2006-01-02")}, http.StatusOK
	if problem != nil {
		data["Problem"], status = shared.UserSafeMessage(problem), http.StatusBadRequest
	}
	h.render(w, r, "pages/finance/credit.html", side, data, status)
}

// act serves a form of a payment's page.
func (h *Handler) act(side Side, done string, act func(r *http.Request, company, user, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := shared.IdentityFromContext(r.Context())
		if !ok {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err := act(r, identity.CompanyID, identity.UserID, id); err != nil {
			h.logger.Warn("unused money", slog.String("side", string(side)), slog.Int64("payment", id), slog.Any("error", err))
			h.page(w, r, side, err)
			return
		}
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: done})
		}
		http.Redirect(w, r, "/finance/"+string(side)+"/credits/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	}
}
