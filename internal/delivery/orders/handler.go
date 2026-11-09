package orders

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler manages delivery order HTTP endpoints.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
}

// NewHandler creates a new handler.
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

// MountRoutes registers routes on the router.
func (h *Handler) MountRoutes(r chi.Router) {
	// View routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDeliveryOrderView))
		r.Get("/", h.list)
		r.Get("/{id}", h.show)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDeliveryReturnView))
		r.Get("/returns/{returnID}", h.showReturn)
	})

	// Create routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderCreate))
		r.Get("/new", h.showForm)
		r.Post("/", h.create)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryReturnCreate))
		r.Get("/{id}/returns/new", h.showReturnForm)
		r.Post("/{id}/returns", h.createReturn)
	})

	// Edit routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderEdit))
		r.Get("/{id}/edit", h.showEditForm)
		r.Post("/{id}/edit", h.update)
	})

	// Action routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderConfirm))
		r.Post("/{id}/confirm", h.confirm)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryReturnPost))
		r.Post("/returns/{returnID}/confirm", h.confirmReturn)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderShip))
		r.Post("/{id}/ship", h.ship)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderComplete))
		r.Post("/{id}/complete", h.complete)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderCancel))
		r.Post("/{id}/cancel", h.cancel)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermDeliveryReturnVoid))
		r.Post("/returns/{returnID}/cancel", h.cancelReturn)
	})
}

// list handles GET /delivery/orders
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	companyID := getCompanyID(r)

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit := 20
	offset := (page - 1) * limit

	req := ListRequest{
		CompanyID: companyID,
		Limit:     limit,
		Offset:    offset,
		SortBy:    r.URL.Query().Get("sort"),
		SortDir:   r.URL.Query().Get("dir"),
	}

	if s := r.URL.Query().Get("status"); s != "" {
		if status := Status(s); status.IsValid() {
			req.Status = &status
		}
	}
	if s := r.URL.Query().Get("search"); s != "" {
		req.Search = &s
	}

	h.logger.Info("List orders request", "companyID", companyID)
	orders, total, err := h.service.List(ctx, req)
	if err != nil {
		h.logger.Error("list orders failed", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/delivery/orders_list.html", map[string]interface{}{
		"DeliveryOrders": orders,
		"CurrentPage":    page,
		"TotalPages":     (total + limit - 1) / limit,
		"TotalCount":     total,
		"Filters": map[string]interface{}{
			"Status":   r.URL.Query().Get("status"),
			"Search":   r.URL.Query().Get("search"),
			"DateFrom": r.URL.Query().Get("date_from"),
			"DateTo":   r.URL.Query().Get("date_to"),
			"SortBy":   r.URL.Query().Get("sort"),
			"SortDir":  r.URL.Query().Get("dir"),
		},
	})
}

// show handles GET /delivery/orders/{id}
func (h *Handler) show(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	order, err := h.service.GetWithDetails(ctx, id, getCompanyID(r))
	if err != nil {
		h.logger.Error("get order failed", "error", err, "id", id)
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	lines, _ := h.service.GetLinesWithDetails(ctx, id)

	h.render(w, r, "pages/delivery/order_detail.html", map[string]interface{}{
		"DeliveryOrder": order,
		"Lines":         lines,
	})
}

// showForm handles GET /delivery/orders/new
func (h *Handler) showForm(w http.ResponseWriter, r *http.Request) {
	soID := r.URL.Query().Get("sales_order_id")
	h.render(w, r, "pages/delivery/order_form.html", map[string]interface{}{
		"SalesOrderID": soID,
	})
}

// create handles POST /delivery/orders
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(r)
	companyID := getCompanyID(r)

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}

	salesOrderID, _ := strconv.ParseInt(r.FormValue("sales_order_id"), 10, 64)
	warehouseID, _ := strconv.ParseInt(r.FormValue("warehouse_id"), 10, 64)
	deliveryDate, _ := time.Parse("2006-01-02", r.FormValue("delivery_date"))

	lines, formErr := parseLines(r)
	if formErr != nil {
		h.renderFormErrorStatus(w, r, formErr, http.StatusBadRequest)
		return
	}

	req := CreateRequest{
		CompanyID:    companyID,
		SalesOrderID: salesOrderID,
		WarehouseID:  warehouseID,
		DeliveryDate: deliveryDate,
		Lines:        lines,
	}
	if v := r.FormValue("driver_name"); v != "" {
		req.DriverName = &v
	}
	if v := r.FormValue("vehicle_number"); v != "" {
		req.VehicleNumber = &v
	}
	if v := r.FormValue("notes"); v != "" {
		req.Notes = &v
	}

	order, err := h.service.Create(ctx, req, userID)
	if err != nil {
		h.logger.Error("create order failed", "error", err)
		h.renderFormError(w, r, map[string]string{"_form": shared.UserSafeMessage(err)})
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(order.ID, 10), "Order created")
}

// showEditForm handles GET /delivery/orders/{id}/edit
func (h *Handler) showEditForm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)

	// The edit form shows the sales order number and warehouse name, which only
	// the joined view carries; GetByID returns the bare record without them.
	order, err := h.service.GetWithDetails(ctx, id, getCompanyID(r))
	if err != nil {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/delivery/order_edit.html", map[string]interface{}{
		"DeliveryOrder": order,
	})
}

// update handles POST /delivery/orders/{id}/edit
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}

	req := UpdateRequest{}
	if d := r.FormValue("delivery_date"); d != "" {
		t, _ := time.Parse("2006-01-02", d)
		req.DeliveryDate = &t
	}
	if v := r.FormValue("driver_name"); v != "" {
		req.DriverName = &v
	}
	if v := r.FormValue("notes"); v != "" {
		req.Notes = &v
	}

	if _, err := h.service.Update(ctx, id, getCompanyID(r), req); err != nil {
		h.logger.Error("update failed", "error", err, "id", id)
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		h.renderFormError(w, r, map[string]string{"_form": shared.UserSafeMessage(err)})
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Order updated")
}

// confirm handles POST /delivery/orders/{id}/confirm
func (h *Handler) confirm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	if _, err := h.service.Confirm(ctx, id, getCompanyID(r), userID); err != nil {
		h.logger.Error("confirm failed", "error", err, "id", id)
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10))
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Order confirmed")
}

// ship handles POST /delivery/orders/{id}/ship
func (h *Handler) ship(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	req := MarkInTransitRequest{UpdatedBy: userID}
	if t := r.FormValue("tracking_number"); t != "" {
		req.TrackingNumber = &t
	}

	if _, err := h.service.MarkInTransit(ctx, id, getCompanyID(r), req); err != nil {
		h.logger.Error("ship failed", "error", err, "id", id)
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10))
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Order shipped")
}

// complete handles POST /delivery/orders/{id}/complete
func (h *Handler) complete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	deliveredAt := time.Now()
	if d := r.FormValue("delivered_at"); d != "" {
		deliveredAt, _ = time.Parse("2006-01-02", d)
	}

	req := MarkDeliveredRequest{
		DeliveredAt: deliveredAt,
		UpdatedBy:   userID,
	}

	if _, err := h.service.MarkDelivered(ctx, id, getCompanyID(r), req); err != nil {
		h.logger.Error("complete failed", "error", err, "id", id)
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10))
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Order completed")
}

// cancel handles POST /delivery/orders/{id}/cancel
func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	reason := r.FormValue("cancellation_reason")
	if reason == "" {
		h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Reason required")
		return
	}

	req := CancelRequest{Reason: reason, CancelledBy: userID}

	if _, err := h.service.Cancel(ctx, id, getCompanyID(r), req); err != nil {
		h.logger.Error("cancel failed", "error", err, "id", id)
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10))
		return
	}

	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Order cancelled")
}

// Helpers

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tmpl string, data map[string]interface{}) {
	h.renderStatus(w, r, tmpl, data, http.StatusOK)
}

func (h *Handler) renderStatus(w http.ResponseWriter, r *http.Request, tmpl string, data map[string]interface{}, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken := ""
	var flash *shared.FlashMessage
	if sess != nil {
		csrfToken, _ = h.csrf.EnsureToken(r.Context(), sess)
		flash = sess.PopFlash()
	}

	if data == nil {
		data = make(map[string]interface{})
	}
	data["CSRFToken"] = csrfToken

	td := view.TemplateData{CSRFToken: csrfToken, Flash: flash, Data: data}
	if err := h.templates.RenderStatus(w, tmpl, td, status); err != nil {
		h.logger.Error("render failed", "error", err, "template", tmpl)
		http.Error(w, "Render Error", http.StatusInternalServerError)
	}
}

func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, url, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: message})
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// actionFailed answers a failed action on an order or return: 404 when it
// is unknown or belongs to another company (ErrNotFound), otherwise a
// redirect to url with the error as the flash message ("Quality hold #<id>:
// <reason>" for a quality hold on the stock movement).
func (h *Handler) actionFailed(w http.ResponseWriter, r *http.Request, err error, url string) {
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	if msg, held := inventory.QualityHoldMessage(err); held {
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: msg})
		}
		http.Redirect(w, r, url, http.StatusSeeOther)
		return
	}
	h.redirect(w, r, url, shared.UserSafeMessage(err))
}

func (h *Handler) renderFormError(w http.ResponseWriter, r *http.Request, errors map[string]string) {
	h.renderFormErrorStatus(w, r, errors, http.StatusOK)
}

// renderFormErrorStatus re-renders the delivery order form with errors and
// the given status.
func (h *Handler) renderFormErrorStatus(w http.ResponseWriter, r *http.Request, errors map[string]string, status int) {
	h.renderStatus(w, r, "pages/delivery/order_form.html", map[string]interface{}{
		"Errors":   errors,
		"FormData": r.Form,
	}, status)
}

// getUserID returns the signed-in user from the session, or 0 when there is
// none (writes then fail on the users foreign key instead of using a
// fabricated actor).
func getUserID(r *http.Request) int64 {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		if id, err := strconv.ParseInt(sess.User(), 10, 64); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

// getCompanyID returns the session's active company, or 0 when there is
// none (fail closed: there is no implicit company). It scopes the list, sets
// the company of a new order or return, and is passed to every by-id service
// call (show, edit, update, confirm, ship, complete, cancel and the return
// routes), which answer ErrNotFound for an order or return of another
// company and for 0 (FIND-036).
func getCompanyID(r *http.Request) int64 {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		if id, err := strconv.ParseInt(sess.Get("company_id"), 10, 64); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

// parseLines reads the posted delivery line arrays. so_line_id[],
// product_id[] and quantity[] must have one value per line ("line %d is
// incomplete" otherwise) and every value must parse; an error names the
// field and line. The second result is the form errors to render with 400.
func parseLines(r *http.Request) ([]CreateLineReq, map[string]string) {
	soLineIDs := r.Form["so_line_id[]"]
	productIDs := r.Form["product_id[]"]
	quantities := r.Form["quantity[]"]

	if len(soLineIDs) == 0 {
		return nil, map[string]string{"lines": "At least one line required"}
	}
	n := len(soLineIDs)
	for _, values := range [][]string{productIDs, quantities} {
		if len(values) != n {
			return nil, map[string]string{"lines": fmt.Sprintf("line %d is incomplete", min(len(values), n)+1)}
		}
	}

	lines := make([]CreateLineReq, 0, n)
	for i := range soLineIDs {
		line := i + 1
		soLineID, err := strconv.ParseInt(strings.TrimSpace(soLineIDs[i]), 10, 64)
		if err != nil || soLineID <= 0 {
			return nil, lineError(line, "so_line_id is not a valid id")
		}
		productID, err := strconv.ParseInt(strings.TrimSpace(productIDs[i]), 10, 64)
		if err != nil || productID <= 0 {
			return nil, lineError(line, "product_id is not a valid id")
		}
		// Rejects NaN, infinities and what NUMERIC(14,4) cannot hold; the
		// message is "line N: quantity is not a number" / "is too large".
		qty, err := salesshared.ParseFormNumber("quantity", line, quantities[i], false)
		if err != nil {
			return nil, map[string]string{"lines": err.Error()}
		}

		lines = append(lines, CreateLineReq{
			SalesOrderLineID:  soLineID,
			ProductID:         productID,
			QuantityToDeliver: qty,
			LineOrder:         i,
		})
	}

	return lines, nil
}

func lineError(line int, message string) map[string]string {
	return map[string]string{"lines": fmt.Sprintf("line %d: %s", line, message)}
}
