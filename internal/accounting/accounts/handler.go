package accounts

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	service   *Service
	logger    *slog.Logger
	templates *view.Engine
	pool      *pgxpool.Pool // nil: the chart is read-only
}

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine) *Handler {
	return &Handler{logger: logger, service: service, templates: templates}
}

func sessionCompany(r *http.Request) int64 {
	id, _ := shared.CompanyIDFromContext(r.Context())
	return id
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	accounts, err := h.service.List(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list accounts", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	data := map[string]any{"Accounts": accounts}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{Title: "Chart of Accounts", Flash: flash, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Data: data}
	if err := h.templates.Render(w, "pages/accounting/coa_list.html", viewData); err != nil {
		h.logger.Error("render coa", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}
