package products

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/categories"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/suppliers"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/taxes"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/units"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger          *slog.Logger
	service         *Service
	categoryService *categories.Service
	unitService     *units.Service
	taxService      *taxes.Service
	supplierService *suppliers.Service
	templates       *view.Engine
	csrf            *internalShared.CSRFManager
	sessions        *internalShared.SessionManager
	rbac            rbac.Middleware
	pool            *pgxpool.Pool // of further units, see SetUnits
}

func NewHandler(
	logger *slog.Logger,
	service *Service,
	categoryService *categories.Service,
	unitService *units.Service,
	taxService *taxes.Service,
	supplierService *suppliers.Service,
	templates *view.Engine,
	csrf *internalShared.CSRFManager,
	sessions *internalShared.SessionManager,
	rbac rbac.Middleware,
) *Handler {
	return &Handler{
		logger:          logger,
		service:         service,
		categoryService: categoryService,
		unitService:     unitService,
		taxService:      taxService,
		supplierService: supplierService,
		templates:       templates,
		csrf:            csrf,
		sessions:        sessions,
		rbac:            rbac,
	}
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

	if r.URL.Query().Get("category_id") != "" {
		if id, err := strconv.ParseInt(r.URL.Query().Get("category_id"), 10, 64); err == nil {
			filters.CategoryID = &id
		}
	}
	if r.URL.Query().Get("is_active") != "" {
		isActive := r.URL.Query().Get("is_active") == "true"
		filters.IsActive = &isActive
	}

	products, total, err := h.service.List(r.Context(), filters)
	if err != nil {
		h.logger.Error("list products failed", "error", err)
		http.Error(w, "Failed to load products", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/masterdata/products_list.html", map[string]any{
		"Products": products,
		"Filters":  filters,
		"Total":    total,
	}, http.StatusOK)
}

func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid product ID", http.StatusBadRequest)
		return
	}

	product, err := h.service.Get(r.Context(), id)
	if err != nil {
		h.logger.Error("get product failed", "error", err, "id", id)
		http.Error(w, "Product not found", http.StatusNotFound)
		return
	}

	// A record that is not there any more has no name.
	category, _ := h.categoryService.Get(r.Context(), shared.ScopeFrom(r.Context()).CompanyID, product.CategoryID)
	unit, _ := h.unitService.Get(r.Context(), product.UnitID)
	tax, _ := h.taxService.Get(r.Context(), product.TaxID)
	data := map[string]any{"Product": product, "Category": category.Name, "Unit": unit.Name, "Tax": tax.Name}
	h.unitsOf(r, product, unit.Code, data)
	h.render(w, r, "pages/masterdata/product_detail.html", data, http.StatusOK)
}

func (h *Handler) Form(w http.ResponseWriter, r *http.Request) {
	cats, _, _ := h.categoryService.List(r.Context(), shared.ListFilters{})
	us, _, _ := h.unitService.List(r.Context(), shared.ListFilters{})
	ts, _, _ := h.taxService.List(r.Context(), shared.ListFilters{})
	suppliers, _, _ := h.supplierService.List(r.Context(), shared.ListFilters{Limit: 500})

	h.render(w, r, "pages/masterdata/product_form.html", map[string]any{
		"Errors":     map[string]string{},
		"Product":    nil,
		"Categories": cats,
		"Units":      us,
		"Taxes":      ts,
		"Suppliers":  suppliers,
	}, http.StatusOK)
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	catID, _ := strconv.ParseInt(r.PostFormValue("category_id"), 10, 64)
	unitID, _ := strconv.ParseInt(r.PostFormValue("unit_id"), 10, 64)
	taxID, _ := strconv.ParseInt(r.PostFormValue("tax_id"), 10, 64)
	price, minStock, reorderTarget := amount(r, "price"), amount(r, "min_stock"), amount(r, "reorder_target")
	preferredSupplierID, _ := strconv.ParseInt(r.PostFormValue("preferred_supplier_id"), 10, 64)
	active := r.PostFormValue("is_active") == "on"

	product := Product{
		Code:       r.PostFormValue("code"),
		Name:       r.PostFormValue("name"),
		CategoryID: catID,
		UnitID:     unitID,
		TaxID:      taxID,
		Price:      price,
		CostMethod: r.PostFormValue("cost_method"),
		MinStock:   minStock, ReorderTarget: reorderTarget, PreferredSupplierID: preferredSupplierID,
		WeightKg: amount(r, "weight_kg"), VolumeCbm: amount(r, "volume_cbm"), TrackBatch: r.PostFormValue("track_batch") == "on", TrackSerial: r.PostFormValue("track_serial") == "on",
		IsActive: active, ForEveryone: r.PostFormValue("for_everyone") == "on",
	}

	var created Product
	_, err := internalShared.ParseOptionalMoney(r.PostFormValue("price"))
	if !errors.Is(err, internalShared.ErrUnclearAmount) {
		created, err = h.service.Create(r.Context(), product)
	}
	if err != nil {
		h.logger.Error("create product failed", "error", err)
		cats, _, _ := h.categoryService.List(r.Context(), shared.ListFilters{})
		us, _, _ := h.unitService.List(r.Context(), shared.ListFilters{})
		ts, _, _ := h.taxService.List(r.Context(), shared.ListFilters{})
		suppliers, _, _ := h.supplierService.List(r.Context(), shared.ListFilters{Limit: 500})
		h.render(w, r, "pages/masterdata/product_form.html", map[string]any{
			"Errors":     map[string]string{"general": internalShared.UserMessage(err)},
			"Product":    nil,
			"Categories": cats,
			"Units":      us,
			"Taxes":      ts,
			"Suppliers":  suppliers,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/products/"+strconv.FormatInt(created.ID, 10), "success", "Product created successfully")
}

// amount reads a number of the form, blank being zero. Anything that is not a
// plain decimal becomes -1, which the service refuses with its message.
func amount(r *http.Request, field string) float64 {
	v, err := internalShared.ParseOptionalAmount(r.PostFormValue(field))
	if err != nil {
		return -1
	}
	return v
}

func (h *Handler) EditForm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid product ID", http.StatusBadRequest)
		return
	}

	product, err := h.service.Get(r.Context(), id)
	if err != nil {
		h.logger.Error("get product failed", "error", err, "id", id)
		http.Error(w, "Product not found", http.StatusNotFound)
		return
	}

	cats, _, _ := h.categoryService.List(r.Context(), shared.ListFilters{})
	us, _, _ := h.unitService.List(r.Context(), shared.ListFilters{})
	ts, _, _ := h.taxService.List(r.Context(), shared.ListFilters{})
	suppliers, _, _ := h.supplierService.List(r.Context(), shared.ListFilters{Limit: 500})

	h.render(w, r, "pages/masterdata/product_form.html", map[string]any{
		"Errors":     map[string]string{},
		"Product":    product,
		"Categories": cats,
		"Units":      us,
		"Taxes":      ts,
		"Suppliers":  suppliers,
	}, http.StatusOK)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid product ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	catID, _ := strconv.ParseInt(r.PostFormValue("category_id"), 10, 64)
	unitID, _ := strconv.ParseInt(r.PostFormValue("unit_id"), 10, 64)
	taxID, _ := strconv.ParseInt(r.PostFormValue("tax_id"), 10, 64)
	price, minStock, reorderTarget := amount(r, "price"), amount(r, "min_stock"), amount(r, "reorder_target")
	preferredSupplierID, _ := strconv.ParseInt(r.PostFormValue("preferred_supplier_id"), 10, 64)
	active := r.PostFormValue("is_active") == "on"

	product := Product{
		Code:       r.PostFormValue("code"),
		Name:       r.PostFormValue("name"),
		CategoryID: catID,
		UnitID:     unitID,
		TaxID:      taxID,
		Price:      price,
		CostMethod: r.PostFormValue("cost_method"),
		MinStock:   minStock, ReorderTarget: reorderTarget, PreferredSupplierID: preferredSupplierID,
		WeightKg: amount(r, "weight_kg"), VolumeCbm: amount(r, "volume_cbm"), TrackBatch: r.PostFormValue("track_batch") == "on", TrackSerial: r.PostFormValue("track_serial") == "on",
		IsActive: active,
	}

	_, err = internalShared.ParseOptionalMoney(r.PostFormValue("price"))
	if !errors.Is(err, internalShared.ErrUnclearAmount) {
		err = h.service.Update(r.Context(), id, product)
	}
	if err != nil {
		product.ID = id
		h.logger.Error("update product failed", "error", err, "id", id)
		cats, _, _ := h.categoryService.List(r.Context(), shared.ListFilters{})
		us, _, _ := h.unitService.List(r.Context(), shared.ListFilters{})
		ts, _, _ := h.taxService.List(r.Context(), shared.ListFilters{})
		suppliers, _, _ := h.supplierService.List(r.Context(), shared.ListFilters{Limit: 500})
		h.render(w, r, "pages/masterdata/product_form.html", map[string]any{
			"Errors":     map[string]string{"general": internalShared.UserMessage(err)},
			"Product":    product,
			"Categories": cats,
			"Units":      us,
			"Taxes":      ts,
			"Suppliers":  suppliers,
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/products/"+strconv.FormatInt(id, 10), "success", "Product updated successfully")
}

func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid product ID", http.StatusBadRequest)
		return
	}

	err = h.service.Delete(r.Context(), id)
	if err != nil {
		h.logger.Error("delete product failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/masterdata/products", "error", internalShared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/masterdata/products", "success", "Product deleted successfully")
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
