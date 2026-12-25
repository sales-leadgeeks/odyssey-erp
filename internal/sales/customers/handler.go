package customers

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	forms     salesshared.Forms
}

// SetForms offers the records of the company to the pages.
func (h *Handler) SetForms(forms salesshared.Forms) { h.forms = forms }

func NewHandler(
	logger *slog.Logger,
	service *Service,
	templates *view.Engine,
	csrf *shared.CSRFManager,
	rbac rbac.Middleware,
) *Handler {
	return &Handler{
		logger:    logger,
		service:   service,
		templates: templates,
		csrf:      csrf,
		rbac:      rbac,
	}
}

type formErrors map[string]string

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	companyID := ident.CompanyID

	// Parse filters
	var isActive *bool
	if r.URL.Query().Get("is_active") != "" {
		val := r.URL.Query().Get("is_active") == "true"
		isActive = &val
	}

	search := r.URL.Query().Get("search")
	var searchPtr *string
	if search != "" {
		searchPtr = &search
	}

	limit := 50
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	h.logger.Info("List customers request", "companyID", companyID)
	customers, total, err := h.service.List(r.Context(), ListCustomersRequest{
		CompanyID: companyID,
		IsActive:  isActive,
		Search:    searchPtr,
		SortBy:    r.URL.Query().Get("sort"),
		SortDir:   r.URL.Query().Get("dir"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		h.logger.Error("list customers failed", "error", err)
		http.Error(w, "Failed to load customers", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/sales/customers_list.html", map[string]any{
		"Customers": customers,
		"Total":     total,
		"Limit":     limit,
		"Offset":    offset,
		"Filters": map[string]any{
			"IsActive": isActive,
			"Search":   searchPtr,
			"SortBy":   r.URL.Query().Get("sort"),
			"SortDir":  r.URL.Query().Get("dir"),
		},
	}, http.StatusOK)
}

func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid customer ID", http.StatusBadRequest)
		return
	}

	customer, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get customer failed", "error", err, "id", id)
		http.Error(w, "Customer not found", http.StatusNotFound)
		return
	}

	currency := "IDR"
	if h.forms.Choices != nil {
		if currency, err = h.forms.Choices.BaseCurrency(r.Context(), ident.CompanyID); err != nil {
			h.logger.Error("currency of the credit limit", slog.Any("error", err))
		}
	}
	h.render(w, r, "pages/sales/customer_detail.html", map[string]any{
		"Customer": customer,
		"Currency": currency,
	}, http.StatusOK)
}

func (h *Handler) ShowForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	companyID := ident.CompanyID

	// Generate customer code
	code, err := h.service.GenerateCode(r.Context(), companyID)
	if err != nil {
		h.logger.Error("generate customer code failed", "error", err)
		code = ""
	}

	h.render(w, r, "pages/sales/customer_form.html", map[string]any{
		"Errors":        formErrors{},
		"GeneratedCode": code,
		"Customer":      nil,
	}, http.StatusOK)
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	companyID := ident.CompanyID
	userID := ident.UserID

	// Parse form data
	creditLimit, creditErr := shared.ParseOptionalMoney(r.PostFormValue("credit_limit"))
	paymentTerms, _ := strconv.Atoi(r.PostFormValue("payment_terms_days"))

	req := CreateCustomerRequest{
		Code:             r.PostFormValue("code"),
		Name:             r.PostFormValue("name"),
		CompanyID:        companyID,
		CreditLimit:      creditLimit,
		PaymentTermsDays: paymentTerms,
		Country:          r.PostFormValue("country"),
	}

	// Optional fields
	if email := r.PostFormValue("email"); email != "" {
		req.Email = &email
	}
	if phone := r.PostFormValue("phone"); phone != "" {
		req.Phone = &phone
	}
	if taxID := r.PostFormValue("tax_id"); taxID != "" {
		req.TaxID = &taxID
	}
	if addr1 := r.PostFormValue("address_line1"); addr1 != "" {
		req.AddressLine1 = &addr1
	}
	if addr2 := r.PostFormValue("address_line2"); addr2 != "" {
		req.AddressLine2 = &addr2
	}
	if city := r.PostFormValue("city"); city != "" {
		req.City = &city
	}
	if state := r.PostFormValue("state"); state != "" {
		req.State = &state
	}
	if postal := r.PostFormValue("postal_code"); postal != "" {
		req.PostalCode = &postal
	}
	if notes := r.PostFormValue("notes"); notes != "" {
		req.Notes = &notes
	}

	var customer *Customer
	err := creditErr
	if err == nil {
		customer, err = h.service.Create(r.Context(), req, userID)
	}
	if err != nil {
		h.logger.Error("create customer failed", "error", err)
		h.render(w, r, "pages/sales/customer_form.html", map[string]any{
			"Errors":        formErrors{"general": salesshared.UserMessage(err)},
			"GeneratedCode": req.Code,
			"Customer":      nil,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/sales/customers/"+strconv.FormatInt(customer.ID, 10), "success", "Customer created successfully")
}

func (h *Handler) ShowEditForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid customer ID", http.StatusBadRequest)
		return
	}

	customer, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get customer failed", "error", err, "id", id)
		http.Error(w, "Customer not found", http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/sales/customer_form.html", map[string]any{
		"Errors":   formErrors{},
		"Customer": customer,
	}, http.StatusOK)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid customer ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	req := UpdateCustomerRequest{}

	// Parse optional fields
	if name := r.PostFormValue("name"); name != "" {
		req.Name = &name
	}
	if email := r.PostFormValue("email"); email != "" {
		req.Email = &email
	}
	if phone := r.PostFormValue("phone"); phone != "" {
		req.Phone = &phone
	}
	if taxID := r.PostFormValue("tax_id"); taxID != "" {
		req.TaxID = &taxID
	}
	var creditErr error
	if creditLimit := r.PostFormValue("credit_limit"); creditLimit != "" {
		var val float64
		if val, creditErr = shared.ParseMoney(creditLimit); creditErr == nil {
			req.CreditLimit = &val
		}
	}
	if paymentTerms := r.PostFormValue("payment_terms_days"); paymentTerms != "" {
		if val, err := strconv.Atoi(paymentTerms); err == nil {
			req.PaymentTermsDays = &val
		}
	}
	if addr1 := r.PostFormValue("address_line1"); addr1 != "" {
		req.AddressLine1 = &addr1
	}
	if addr2 := r.PostFormValue("address_line2"); addr2 != "" {
		req.AddressLine2 = &addr2
	}
	if city := r.PostFormValue("city"); city != "" {
		req.City = &city
	}
	if state := r.PostFormValue("state"); state != "" {
		req.State = &state
	}
	if postal := r.PostFormValue("postal_code"); postal != "" {
		req.PostalCode = &postal
	}
	if country := r.PostFormValue("country"); country != "" {
		req.Country = &country
	}
	if notes := r.PostFormValue("notes"); notes != "" {
		req.Notes = &notes
	}
	if isActive := r.PostFormValue("is_active"); isActive != "" {
		val := isActive == "true"
		req.IsActive = &val
	}

	var customer *Customer
	if err = creditErr; err == nil {
		customer, err = h.service.Update(r.Context(), ident.CompanyID, id, req)
	}
	if err != nil {
		h.logger.Error("update customer failed", "error", err, "id", id)
		h.render(w, r, "pages/sales/customer_form.html", map[string]any{
			"Errors":   formErrors{"general": salesshared.UserMessage(err)},
			"Customer": customer,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/sales/customers/"+strconv.FormatInt(customer.ID, 10), "success", "Customer updated successfully")
}

// Deactivate marks the customer inactive (POST /customers/{id}/deactivate,
// guarded by sales.customer.delete).
func (h *Handler) Deactivate(w http.ResponseWriter, r *http.Request) {
	h.setActive(w, r, false)
}

// Reactivate marks the customer active again (POST
// /customers/{id}/reactivate, guarded by sales.customer.delete).
func (h *Handler) Reactivate(w http.ResponseWriter, r *http.Request) {
	h.setActive(w, r, true)
}

func (h *Handler) setActive(w http.ResponseWriter, r *http.Request, active bool) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := salesshared.ParseHeaderID("id", chi.URLParam(r, "id"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid customer ID")
		return
	}

	action, done := h.service.Deactivate, "Customer deactivated"
	if active {
		action, done = h.service.Reactivate, "Customer reactivated"
	}
	detail := "/sales/customers/" + strconv.FormatInt(id, 10)
	if _, err := action(r.Context(), ident.CompanyID, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			shared.WriteHTTPError(w, http.StatusNotFound, "Customer not found")
			return
		}
		h.logger.Error("set customer active failed", "error", err, "id", id, "active", active)
		h.redirectWithFlash(w, r, detail, "error", salesshared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, detail, "success", done)
}

// Helpers
func (h *Handler) render(w http.ResponseWriter, r *http.Request, tmpl string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)

	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}

	viewData := view.TemplateData{
		Title:       "Sales",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}

	if err := h.templates.RenderStatus(w, tmpl, viewData, status); err != nil {
		h.logger.Error("template render failed", "error", err, "template", tmpl)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, url, flashType, message string) {
	sess := shared.SessionFromContext(r.Context())
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: flashType, Message: message})
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// identity returns the session user and active company. ok is false when the
// request has no complete tenant identity; there is no fallback user or
// company, and callers answer 401.
func identity(r *http.Request) (shared.RequestIdentity, bool) {
	return shared.IdentityFromContext(r.Context())
}

// unauthorized answers a request without a session user and active company.
func unauthorized(w http.ResponseWriter) {
	shared.WriteHTTPError(w, http.StatusUnauthorized, "")
}
