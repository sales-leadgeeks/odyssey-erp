package reversals

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the page on which a payment is reversed.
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

// MountRoutes registers the pages of both sides, for those who record their payments.
func (h *Handler) MountRoutes(r chi.Router) {
	for side, permission := range map[Side]string{Receivable: shared.PermFinanceAREdit, Payable: shared.PermFinanceAPPayment} {
		r.With(h.rbac.RequireAll(permission)).Route("/finance/"+string(side)+"/payment-reversals/{id}", func(r chi.Router) {
			r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.page(w, r, side, nil, http.StatusOK) })
			r.Post("/", func(w http.ResponseWriter, r *http.Request) { h.reverse(w, r, side) })
		})
	}
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, side Side, problem error, status int) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	payment, err := h.service.Payment(r.Context(), side, company, id)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.logger.Error("load payment to reverse", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	day := r.PostFormValue("day")
	if day == "" {
		day = time.Now().Format(time.DateOnly)
	}
	data := map[string]any{"Payment": payment, "Side": string(side), "Day": day, "Reason": r.PostFormValue("reason")}
	if problem != nil {
		data["Problem"] = shared.UserSafeMessage(problem)
	}
	if err := h.templates.RenderStatus(w, "pages/finance/payment_reversal.html", view.TemplateData{Title: "Balik pembayaran / Reverse a payment", CSRFToken: shared.CSRFTokenFromContext(r.Context()), CurrentPath: "/finance/" + string(side) + "/payments", Data: data}, status); err != nil {
		h.logger.Error("render payment reversal", slog.Any("error", err))
	}
}

func (h *Handler) reverse(w http.ResponseWriter, r *http.Request, side Side) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	day, err := shared.DayOr(r.PostFormValue("day"), time.Now())
	if err == nil {
		_, err = h.service.Reverse(r.Context(), side, Input{CompanyID: identity.CompanyID, UserID: identity.UserID, PaymentID: id, Day: day, Reason: r.PostFormValue("reason"), Returned: r.PostFormValue("returned") != ""})
	}
	if err != nil {
		h.logger.Warn("reverse payment", slog.String("side", string(side)), slog.Int64("id", id), slog.Any("error", err))
		h.page(w, r, side, err, http.StatusBadRequest)
		return
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Pembayaran dibalik; fakturnya terbuka lagi / The payment was reversed; its invoices are open again"})
	}
	http.Redirect(w, r, "/finance/"+string(side)+"/payments", http.StatusSeeOther)
}
