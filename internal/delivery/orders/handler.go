package orders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler manages delivery order HTTP endpoints.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	forms     *Forms
	lots      *inventory.Repository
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

	if date, err := time.Parse(time.DateOnly, r.URL.Query().Get("date_from")); err == nil {
		req.DateFrom = &date
	}
	if date, err := time.Parse(time.DateOnly, r.URL.Query().Get("date_to")); err == nil {
		req.DateTo = &date
	}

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
		"Taken":         h.taken(r, order, lines),
		"Transport":     h.transport(r, order),
		"Lines":         lines,
		"Seen":          order.UpdatedAt.UTC().Format(time.RFC3339Nano),
	})
}

// SetForms connects the choices that the pages offer.
func (h *Handler) SetForms(forms *Forms) { h.forms = forms }

// ShowLots adds the lots and serial numbers of the goods to the page of a delivery.
func (h *Handler) ShowLots(lots *inventory.Repository) { h.lots = lots }

// transport is the load that carries a delivery, and the trip. A profile without lots serves neither.
func (h *Handler) transport(r *http.Request, order *WithDetails) map[string]any {
	if h.lots == nil {
		return nil
	}
	on, err := h.forms.Transport(r.Context(), order.CompanyID, order.ID)
	if err != nil {
		h.logger.Error("transport of a delivery", "error", err, "id", order.ID)
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("permissions for a delivery", "error", err, "id", order.ID)
	}
	may := func(permissions []string) bool {
		return slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
	}
	return map[string]any{"On": on, "Loads": may(shared.LoadReaders()), "Trips": may(shared.TripReaders())}
}

// taken is what a delivery took of which lots, or would take while it is a draft.
func (h *Handler) taken(r *http.Request, order *WithDetails, details []LineWithDetails) inventory.Taken {
	if h.lots == nil || order.Status == StatusCancelled {
		return inventory.Taken{}
	}
	lines := make([]inventory.TakenLine, 0, len(details))
	for _, line := range details {
		lines = append(lines, inventory.TakenLine{Code: deliveryCode(order.DocNumber, "C", line.ID), Product: line.ProductName, ProductID: line.ProductID, Qty: line.QuantityToDeliver})
	}
	var from int64
	if order.Status == StatusDraft {
		from = order.WarehouseID
	}
	taken, err := h.lots.Taken(r.Context(), getCompanyID(r), from, lines)
	if err != nil {
		h.logger.Error("lots of a delivery", "error", err, "id", order.ID)
	}
	granted, _ := h.rbac.Granted(r)
	taken.Back, taken.Names = fmt.Sprintf("/delivery/orders/%d", order.ID), slices.Contains(granted, shared.PermInventoryEdit)
	return taken
}

// entry is what a form says about a delivery besides its lines.
type entry struct {
	DeliveryDate, DriverName, VehicleNumber, TrackingNumber, Notes string
	Seen                                                           string // when the draft had last been changed
}

func entryOf(r *http.Request) entry {
	return entry{DeliveryDate: r.FormValue("delivery_date"), DriverName: r.FormValue("driver_name"), VehicleNumber: r.FormValue("vehicle_number"), TrackingNumber: r.FormValue("tracking_number"), Notes: r.FormValue("notes"), Seen: r.FormValue("seen")}
}

// enteredLines are the quantities and notes of a form, by sales order line.
func enteredLines(r *http.Request) map[string][3]string {
	entered := map[string][3]string{}
	for i, id := range r.Form["so_line_id[]"] {
		entered[strings.TrimSpace(id)] = [3]string{valueAt(r.Form["quantity[]"], i), valueAt(r.Form["line_notes[]"], i), strings.TrimSpace(valueAt(r.Form["unit[]"], i))}
	}
	return entered
}

// showForm handles GET /delivery/orders/new: first the sales orders that wait for goods,
// then the lines of the one that was chosen.
func (h *Handler) showForm(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	salesOrderID, _ := strconv.ParseInt(query.Get("sales_order_id"), 10, 64)
	if salesOrderID <= 0 && h.forms != nil {
		orders, more, err := h.forms.Orders(r.Context(), getCompanyID(r), query.Get("q"))
		if err != nil {
			h.logger.Error("list sales orders to deliver", "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		h.render(w, r, "pages/delivery/order_pick.html", map[string]interface{}{"Orders": orders, "More": more, "Search": query.Get("q")})
		return
	}
	warehouseID, _ := strconv.ParseInt(query.Get("warehouse_id"), 10, 64)
	h.form(w, r, http.StatusOK, nil, salesOrderID, warehouseID, entry{DeliveryDate: time.Now().Format(time.DateOnly)}, nil, nil, nil)
}

// form renders the lines that can be delivered. order is the delivery order that is being
// changed, nil for a new one; entered what was typed before, nil for everything that is
// left; failed why it was not saved.
func (h *Handler) form(w http.ResponseWriter, r *http.Request, status int, order *WithDetails, salesOrderID, warehouseID int64, header entry, entered map[string][3]string, problems map[string]string, failed error) {
	data := map[string]interface{}{"Entry": header, "Delivery": order}
	products := map[int64]string{}
	if h.forms != nil && salesOrderID > 0 {
		var except int64
		if order != nil {
			except = order.ID
		}
		source, lines, err := h.forms.Lines(r.Context(), getCompanyID(r), salesOrderID, except)
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		if err != nil {
			h.logger.Error("read lines to deliver", "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		warehouses := warehousesOf(lines)
		if warehouseID <= 0 && len(warehouses) > 0 {
			warehouseID = warehouses[0].ID
		}
		var own []LineToDeliver
		if order == nil && !source.Deliverable() {
			data["Reason"], lines, warehouses = shared.UserSafeMessage(ErrSONotDeliverable), nil, nil
		}
		unassigned, started := false, order != nil
		for _, line := range lines {
			products[line.SalesOrderLineID] = line.Name
			started = started || line.Delivered != "0" || line.Reserved != "0"
			typed, known := entered[strconv.FormatInt(line.SalesOrderLineID, 10)]
			// What the draft has stays in its form, or saving would take it out.
			if order == nil || !known {
				unassigned = unassigned || line.Left && line.WarehouseID == nil
				if !line.Left || line.WarehouseID == nil || *line.WarehouseID != warehouseID {
					continue
				}
			}
			line.propose()
			if entered != nil {
				line.Quantity, line.Notes, line.Unit = typed[0], typed[1], typed[2]
			}
			own = append(own, line)
		}
		if unassigned {
			advice := "Batalkan pesanannya dan buat yang baru. / %s Cancel the order and enter it again."
			if started {
				advice = "Buat pesanan baru untuk sisanya. / %s Enter a new order for the rest."
			}
			data["Unassigned"] = "Sebagian barang di pesanan lama ini belum memiliki gudang, jadi tidak dapat dikirim. " + fmt.Sprintf(advice, "Some goods of this old order have no warehouse, so they cannot be delivered.")
		}
		data["SalesOrder"], data["Lines"], data["Warehouses"], data["WarehouseID"] = source, own, warehouses, warehouseID
	}
	if failed != nil {
		problems = map[string]string{"_form": explain(failed, products)}
	}
	data["Errors"] = problems
	h.renderStatus(w, r, "pages/delivery/order_form.html", data, status)
}

// optional is a text that a form can leave blank.
func optional(text string) *string {
	if text = strings.TrimSpace(text); text == "" {
		return nil
	}
	return &text
}

func deliveryDate(text string) (time.Time, map[string]string) {
	date, err := time.Parse(time.DateOnly, strings.TrimSpace(text))
	if err != nil {
		return date, map[string]string{"delivery_date": "Masukkan tanggal pengiriman / Enter the date of the delivery"}
	}
	return date, nil
}

// create handles POST /delivery/orders
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	salesOrderID, _ := strconv.ParseInt(r.FormValue("sales_order_id"), 10, 64)
	warehouseID, _ := strconv.ParseInt(r.FormValue("warehouse_id"), 10, 64)
	header := entryOf(r)
	refuse := func(status int, problems map[string]string, failed error) {
		h.form(w, r, status, nil, salesOrderID, warehouseID, header, enteredLines(r), problems, failed)
	}
	date, problems := deliveryDate(header.DeliveryDate)
	lines, lineProblems := parseLines(r)
	if lineProblems != nil {
		problems = lineProblems
	} else if err := h.inUnits(r.Context(), getCompanyID(r), lines); err != nil {
		problems = map[string]string{"lines": shared.UserMessage(err)}
	}
	if problems != nil {
		refuse(http.StatusBadRequest, problems, nil)
		return
	}
	order, err := h.service.Create(r.Context(), CreateRequest{
		CompanyID:      getCompanyID(r),
		SalesOrderID:   salesOrderID,
		WarehouseID:    warehouseID,
		DeliveryDate:   date,
		DriverName:     optional(header.DriverName),
		VehicleNumber:  optional(header.VehicleNumber),
		TrackingNumber: optional(header.TrackingNumber),
		Notes:          optional(header.Notes),
		Lines:          lines,
	}, getUserID(r))
	if err != nil {
		h.logger.Error("create order failed", "error", err)
		refuse(http.StatusUnprocessableEntity, nil, err)
		return
	}
	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(order.ID, 10), "Surat jalan dibuat sebagai draf / Delivery order created as a draft")
}

// showEditForm handles GET /delivery/orders/{id}/edit
func (h *Handler) showEditForm(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	order, err := h.service.GetWithDetails(r.Context(), id, getCompanyID(r))
	if err != nil {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	if !order.Status.CanEdit() {
		h.actionFailed(w, r, ErrCannotEdit, "/delivery/orders/"+strconv.FormatInt(id, 10))
		return
	}
	lines, err := h.service.GetLinesWithDetails(r.Context(), id)
	if err != nil {
		h.logger.Error("read delivery lines", "error", err, "id", id)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	entered := map[string][3]string{}
	for _, line := range lines {
		note := ""
		if line.Notes != nil {
			note = *line.Notes
		}
		entered[strconv.FormatInt(line.SalesOrderLineID, 10)] = [3]string{strconv.FormatFloat(line.Leaves(), 'f', -1, 64), note, line.Written.Name}
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	header := entry{DeliveryDate: order.DeliveryDate.Format(time.DateOnly), DriverName: text(order.DriverName), VehicleNumber: text(order.VehicleNumber), TrackingNumber: text(order.TrackingNumber), Notes: text(order.Notes), Seen: order.UpdatedAt.UTC().Format(time.RFC3339Nano)}
	h.form(w, r, http.StatusOK, order, order.SalesOrderID, order.WarehouseID, header, entered, nil, nil)
}

// update handles POST /delivery/orders/{id}/edit. A blank field clears what was there, and
// a line without a quantity is taken out.
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	order, err := h.service.GetWithDetails(r.Context(), id, getCompanyID(r))
	if err != nil {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	header := entryOf(r)
	refuse := func(status int, problems map[string]string, failed error) {
		h.form(w, r, status, order, order.SalesOrderID, order.WarehouseID, header, enteredLines(r), problems, failed)
	}
	// A field that the request does not have stays as it is.
	sent := func(field string, value *string) *string {
		if !r.PostForm.Has(field) {
			return nil
		}
		return value
	}
	req := UpdateRequest{
		DriverName:     sent("driver_name", &header.DriverName),
		VehicleNumber:  sent("vehicle_number", &header.VehicleNumber),
		TrackingNumber: sent("tracking_number", &header.TrackingNumber),
		Notes:          sent("notes", &header.Notes),
	}
	if header.Seen != "" {
		seen, err := time.Parse(time.RFC3339Nano, header.Seen)
		if err != nil {
			http.Error(w, "Invalid form", http.StatusBadRequest)
			return
		}
		req.Seen = &seen
	}
	var problems map[string]string
	if r.PostForm.Has("delivery_date") {
		var date time.Time
		date, problems = deliveryDate(header.DeliveryDate)
		req.DeliveryDate = &date
	}
	if r.PostForm.Has("so_line_id[]") {
		lines, lineProblems := parseLines(r)
		if req.Lines = &lines; lineProblems != nil {
			problems = lineProblems
		} else if err := h.inUnits(r.Context(), getCompanyID(r), lines); err != nil {
			problems = map[string]string{"lines": shared.UserMessage(err)}
		}
	}
	if problems != nil {
		refuse(http.StatusBadRequest, problems, nil)
		return
	}
	_, err = h.service.Update(r.Context(), id, getCompanyID(r), req)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.logger.Error("update failed", "error", err, "id", id)
		refuse(http.StatusUnprocessableEntity, nil, err)
		return
	}
	h.redirect(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Surat jalan disimpan / Delivery order saved")
}

// confirm handles POST /delivery/orders/{id}/confirm
func (h *Handler) confirm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	seen := time.Time{} // when the page had last been changed; a request may leave it out
	if text := r.FormValue("seen"); text != "" {
		var err error
		if seen, err = time.Parse(time.RFC3339Nano, text); err != nil {
			http.Error(w, "Invalid form", http.StatusBadRequest)
			return
		}
	}
	if _, err := h.service.ConfirmSeen(ctx, id, getCompanyID(r), userID, seen); err != nil {
		h.logger.Error("confirm failed", "error", err, "id", id)
		if errors.Is(err, ErrEdited) {
			h.refused(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Surat jalan ini diubah setelah Anda membukanya. Periksa lagi, lalu konfirmasi. / This delivery order was changed after you opened it. Check it and confirm again.")
			return
		}
		var line *LineError
		if errors.As(err, &line) {
			products := map[int64]string{}
			lines, _ := h.service.GetLinesWithDetails(ctx, id) // without them the product is not named
			for _, line := range lines {
				products[line.SalesOrderLineID] = line.ProductName
			}
			h.refused(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), explain(err, products))
			return
		}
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

// arrival is the moment that a day of arrival stands for: now for today, and the end of a day that is over, because the
// goods may have left on the same day.
func arrival(text string, now time.Time) (time.Time, error) {
	today := shared.BusinessDate(now)
	day, err := shared.DayOr(text, today)
	switch {
	case err != nil:
		return time.Time{}, err
	case day.Equal(today):
		return now, nil
	case day.After(today):
		return time.Time{}, ErrArrivesLater
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 0, shared.BusinessLocation), nil
}

// complete handles POST /delivery/orders/{id}/complete
func (h *Handler) complete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	userID := getUserID(r)

	deliveredAt, err := arrival(r.FormValue("delivered_at"), time.Now())
	if err == nil {
		_, err = h.service.MarkDelivered(ctx, id, getCompanyID(r), MarkDeliveredRequest{DeliveredAt: deliveredAt, UpdatedBy: userID})
	}
	if err != nil {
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
		h.refused(w, r, "/delivery/orders/"+strconv.FormatInt(id, 10), "Tuliskan alasan pembatalan / Enter the reason for cancelling")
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

	td := view.TemplateData{Title: "Surat jalan / Delivery order", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: data}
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
	message := shared.UserSafeMessage(err)
	if hold, held := inventory.QualityHoldMessage(err); held {
		message = hold
	}
	h.refused(w, r, url, message)
}

func (h *Handler) refused(w http.ResponseWriter, r *http.Request, url, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "error", Message: message})
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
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
// field and line. Lines without a quantity are left out. The second result is the form
// errors to render with 400.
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
		qty, err := salesshared.ParseFormNumber("quantity", line, quantities[i], true)
		if err != nil {
			return nil, map[string]string{"lines": err.Error()}
		}
		if qty == 0 {
			continue
		}

		lines = append(lines, CreateLineReq{
			SalesOrderLineID:  soLineID,
			ProductID:         productID,
			QuantityToDeliver: qty,
			Notes:             optional(valueAt(r.Form["line_notes[]"], i)),
			Written:           units.Written{Unit: units.Unit{Name: strings.TrimSpace(valueAt(r.Form["unit[]"], i))}}, // see inUnits
			LineOrder:         i,
		})
	}
	if len(lines) == 0 {
		return nil, map[string]string{"lines": "Masukkan jumlah untuk setidaknya satu baris / Enter a quantity for at least one line"}
	}

	return lines, nil
}

// inUnits finds the units that lines name, and what their quantities are in the base unit.
func (h *Handler) inUnits(ctx context.Context, companyID int64, lines []CreateLineReq) error {
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.SalesOrderLineID
	}
	var of map[int64]Sold
	if h.forms != nil {
		var err error
		if of, err = h.forms.Units(ctx, companyID, ids); err != nil {
			return err
		}
	}
	for i := range lines {
		line := &lines[i]
		sold, known := of[line.ProductID]
		if !known { // of another order, which the service says
			line.Written = units.Written{}
			continue
		}
		var err error
		if line.QuantityToDeliver, line.Written, err = sold.write(line.LineOrder+1, line.Written.Name, line.QuantityToDeliver); err != nil {
			return err
		}
	}
	return nil
}

func lineError(line int, message string) map[string]string {
	return map[string]string{"lines": fmt.Sprintf("line %d: %s", line, message)}
}
