package banks

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the pages of statements.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
}

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf}
}

// MountRoutes registers the routes below /accounting/banks.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/statements", h.list)
	r.Post("/statements/import", h.importElsewhere)
	r.Get("/statements/{id}", h.show)
	r.Post("/statements/{id}/confirm", h.check)
}

const statementsPath = "/accounting/banks/statements"

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "bank statements", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.Render(w, page, view.TemplateData{Title: title, CurrentPath: statementsPath, CSRFToken: token, Flash: flash, Data: data}); err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	account, _ := strconv.ParseInt(r.URL.Query().Get("account"), 10, 64)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 100000)
	statements, more, err := h.service.Statements(r.Context(), company, account, page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	accounts, err := h.service.Accounts(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/accounting/bank_statements.html", "Mutasi bank / Bank statements", map[string]any{"Statements": statements, "Accounts": accounts, "Account": account, "Newer": page - 1, "Older": page + 1, "More": more})
}

// importElsewhere leads to the page of the account, where the file is compared with what is there already.
func (h *Handler) importElsewhere(w http.ResponseWriter, r *http.Request) {
	path := "/finance/banking/accounts"
	if id, err := strconv.ParseInt(r.FormValue("bank_account_id"), 10, 64); err == nil && id > 0 {
		path += "/" + strconv.FormatInt(id, 10)
	}
	h.leave(w, r, path, "Pilih berkasnya di sini, pada rekeningnya. / Choose the file here, at its account.")
}

func (h *Handler) leave(w http.ResponseWriter, r *http.Request, path, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: message})
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *Handler) show(w http.ResponseWriter, r *http.Request) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	statement, err := h.service.Statement(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	lines, err := h.service.Lines(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/accounting/bank_reconciliation.html", "Mutasi bank / Bank statement", map[string]any{"Statement": statement, "Lines": lines})
}

func (h *Handler) check(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.Check(r.Context(), identity.CompanyID, identity.UserID, id); err != nil {
		h.fail(w, r, err)
		return
	}
	h.leave(w, r, statementsPath+"/"+strconv.FormatInt(id, 10), "Mutasi ditandai sudah diperiksa / The statement is marked as checked")
}
