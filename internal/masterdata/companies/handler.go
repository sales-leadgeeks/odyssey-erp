package companies

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *internalShared.CSRFManager
	sessions  *internalShared.SessionManager
	rbac      rbac.Middleware
	logos     *letterhead.Store
}

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *internalShared.CSRFManager, sessions *internalShared.SessionManager, rbac rbac.Middleware, logos *letterhead.Store) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, logos: logos}
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 10
	}
	filters := shared.ListFilters{
		Page:    page,
		Limit:   limit,
		Search:  r.URL.Query().Get("search"),
		SortBy:  r.URL.Query().Get("sort"),
		SortDir: r.URL.Query().Get("dir"),
	}

	companies, total, err := h.service.List(r.Context(), filters)
	if err != nil {
		h.logger.Error("list companies failed", "error", err)
		http.Error(w, "Failed to load companies", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/masterdata/companies_list.html", map[string]any{
		"Companies": companies,
		"Filters":   filters,
		"Total":     total,
	}, http.StatusOK)
}

func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid company ID", http.StatusBadRequest)
		return
	}

	company, err := h.service.Get(r.Context(), id)
	if err != nil {
		h.logger.Error("get company failed", "error", err, "id", id)
		http.Error(w, "Company not found", http.StatusNotFound)
		return
	}

	logo, err := h.logos.Get(r.Context(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.logger.Error("get logo of company", "error", err, "id", id)
	}
	h.render(w, r, "pages/masterdata/company_detail.html", map[string]any{
		"Company": company,
		"HasLogo": len(logo.Content) > 0,
		"MayEdit": shared.ScopeFrom(r.Context()).Shared,
	}, http.StatusOK)
}

func (h *Handler) Form(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "pages/masterdata/company_form.html", map[string]any{
		"Errors":  map[string]string{},
		"Company": nil,
	}, http.StatusOK)
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	company := Company{
		Code:    r.PostFormValue("code"),
		Name:    r.PostFormValue("name"),
		Address: r.PostFormValue("address"),
		TaxID:   r.PostFormValue("tax_id"),

		ARReminderDays:  daysField(r, "ar_reminder_days"),
		FiscalYearStart: fiscalYearStartField(r),

		RefuseExpiredLots: r.PostFormValue("expired_lots") == "refuse",
		ExpiryNoticeDays:  daysField(r, "expiry_notice_days"),

		Currency: strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency"))),
	}

	created, err := h.service.Create(r.Context(), company)
	if err != nil {
		h.logger.Error("create company failed", "error", err)
		h.render(w, r, "pages/masterdata/company_form.html", map[string]any{
			"Errors":  map[string]string{"general": internalShared.UserMessage(err)},
			"Company": company, // as it was typed, without an id
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/companies/"+strconv.FormatInt(created.ID, 10), "success", "Company created successfully")
}

// fiscalYearStartField reads the month in which the fiscal year starts. A form without it
// leaves it as it is; what is not a month is refused by the validation.
func fiscalYearStartField(r *http.Request) int {
	raw := strings.TrimSpace(r.PostFormValue("fiscal_year_start"))
	if raw == "" {
		return 0
	}
	month, err := strconv.Atoi(raw)
	if err != nil || month == 0 {
		return -1
	}
	return month
}

// daysField reads an optional number of days. Text that is not a number
// becomes -1, which the service refuses.
func daysField(r *http.Request, name string) int {
	raw := strings.TrimSpace(r.PostFormValue(name))
	if raw == "" {
		return 0
	}
	days, err := strconv.Atoi(raw)
	if err != nil {
		return -1
	}
	return days
}

func (h *Handler) EditForm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid company ID", http.StatusBadRequest)
		return
	}

	company, err := h.service.Get(r.Context(), id)
	if err != nil {
		h.logger.Error("get company failed", "error", err, "id", id)
		http.Error(w, "Company not found", http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/masterdata/company_form.html", map[string]any{
		"Errors":  map[string]string{},
		"Company": company,
	}, http.StatusOK)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid company ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	company := Company{
		Code:    r.PostFormValue("code"),
		Name:    r.PostFormValue("name"),
		Address: r.PostFormValue("address"),
		TaxID:   r.PostFormValue("tax_id"),

		ARReminderDays:  daysField(r, "ar_reminder_days"),
		FiscalYearStart: fiscalYearStartField(r),

		RefuseExpiredLots: r.PostFormValue("expired_lots") == "refuse",
		ExpiryNoticeDays:  daysField(r, "expiry_notice_days"),
	}

	if !r.PostForm.Has("expired_lots") { // the page leaves out what this release does not use
		if was, err := h.service.Get(r.Context(), id); err == nil {
			company.RefuseExpiredLots, company.ExpiryNoticeDays = was.RefuseExpiredLots, was.ExpiryNoticeDays
		}
	}
	err = h.service.Update(r.Context(), id, company)
	if err != nil {
		company.ID = id
		h.logger.Error("update company failed", "error", err, "id", id)
		h.render(w, r, "pages/masterdata/company_form.html", map[string]any{
			"Errors":  map[string]string{"general": internalShared.UserMessage(err)},
			"Company": company,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/companies/"+strconv.FormatInt(id, 10), "success", "Company updated successfully")
}

func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid company ID", http.StatusBadRequest)
		return
	}

	err = h.service.Delete(r.Context(), id)
	if err != nil {
		h.logger.Error("delete company failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/masterdata/companies", "error", internalShared.UserMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/companies", "success", "Company deleted successfully")
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := internalShared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *internalShared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       "Master Data",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, template, viewData, status); err != nil {
		h.logger.Error("render template", "error", err, "template", template)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := internalShared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(internalShared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}
