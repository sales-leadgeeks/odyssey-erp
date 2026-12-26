package suppliers

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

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
	course    Course
}

// Course returns what the page of a supplier shows of its scores over the months to whoever asks, nil for nothing.
type Course func(r *http.Request, companyID, supplierID int64) any

// ShowCourse adds that to the page.
func (h *Handler) ShowCourse(course Course) { h.course = course }

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *internalShared.CSRFManager, sessions *internalShared.SessionManager, rbac rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac}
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

	suppliers, total, err := h.service.List(r.Context(), filters)
	if err != nil {
		h.logger.Error("list suppliers failed", "error", err)
		http.Error(w, "Failed to load suppliers", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/masterdata/suppliers_list.html", map[string]any{
		"Suppliers": suppliers,
		"Filters":   filters,
		"Total":     total,
	}, http.StatusOK)
}

func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid supplier ID", http.StatusBadRequest)
		return
	}

	supplier, err := h.service.Get(r.Context(), shared.ScopeFrom(r.Context()).CompanyID, id)
	if err != nil {
		h.logger.Error("get supplier failed", "error", err, "id", id)
		http.Error(w, "Supplier not found", http.StatusNotFound)
		return
	}

	data := map[string]any{"Supplier": supplier}
	if company := shared.ScopeFrom(r.Context()).CompanyID; h.course != nil {
		if course := h.course(r, company, id); course != nil {
			data["Course"] = course
		}
	}
	h.render(w, r, "pages/masterdata/supplier_detail.html", data, http.StatusOK)
}

func (h *Handler) Form(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "pages/masterdata/supplier_form.html", map[string]any{
		"Errors":   map[string]string{},
		"Supplier": nil,
	}, http.StatusOK)
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	supplier := Supplier{
		Code:    r.PostFormValue("code"),
		Name:    r.PostFormValue("name"),
		Address: r.PostFormValue("address"),
		TaxID:   taxID(r.PostFormValue("tax_id")),
		Email:   r.PostFormValue("email"),
		Phone:   r.PostFormValue("phone"),

		IsActive: r.PostFormValue("is_active") == "on", ForEveryone: r.PostFormValue("for_everyone") == "on",
	}

	created, err := h.service.Create(r.Context(), supplier)
	if err != nil {
		h.logger.Error("create supplier failed", "error", err)
		h.render(w, r, "pages/masterdata/supplier_form.html", map[string]any{
			"Errors":   map[string]string{"general": internalShared.UserMessage(err)},
			"Supplier": nil,
			"Typed":    supplier,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/suppliers/"+strconv.FormatInt(created.ID, 10), "success", "Supplier created successfully")
}

func (h *Handler) EditForm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid supplier ID", http.StatusBadRequest)
		return
	}

	supplier, err := h.service.Get(r.Context(), shared.ScopeFrom(r.Context()).CompanyID, id)
	if err != nil {
		h.logger.Error("get supplier failed", "error", err, "id", id)
		http.Error(w, "Supplier not found", http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/masterdata/supplier_form.html", map[string]any{
		"Errors":   map[string]string{},
		"Supplier": supplier,
	}, http.StatusOK)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid supplier ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	supplier := Supplier{
		Code:    r.PostFormValue("code"),
		Name:    r.PostFormValue("name"),
		Address: r.PostFormValue("address"),
		TaxID:   taxID(r.PostFormValue("tax_id")),
		Email:   r.PostFormValue("email"),
		Phone:   r.PostFormValue("phone"),

		IsActive: r.PostFormValue("is_active") == "on", ForEveryone: r.PostFormValue("for_everyone") == "on",
	}

	err = h.service.Update(r.Context(), shared.ScopeFrom(r.Context()).CompanyID, id, supplier)
	if err != nil {
		h.logger.Error("update supplier failed", "error", err, "id", id)
		supplier.ID = id
		h.render(w, r, "pages/masterdata/supplier_form.html", map[string]any{
			"Errors":   map[string]string{"general": internalShared.UserMessage(err)},
			"Supplier": supplier,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/suppliers/"+strconv.FormatInt(id, 10), "success", "Supplier updated successfully")
}

func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid supplier ID", http.StatusBadRequest)
		return
	}

	err = h.service.Delete(r.Context(), id)
	if err != nil {
		h.logger.Error("delete supplier failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/masterdata/suppliers", "error", internalShared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/suppliers", "success", "Supplier deleted successfully")
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	data["MayShare"] = shared.ScopeFrom(r.Context()).Shared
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

// taxID drops the dots and hyphens that people write in a tax number.
func taxID(text string) string { return strings.NewReplacer(".", "", "-", "", " ", "").Replace(text) }
