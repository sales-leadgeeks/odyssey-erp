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
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/products"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

type Handler struct {
	logger           *slog.Logger
	service          *Service
	customerService  *customers.Service
	quotationService *quotations.Service
	productService   *products.Service
	templates        *view.Engine
	csrf             *shared.CSRFManager
	rbac             rbac.Middleware
	enqueuer         TaskEnqueuer
	forms            salesshared.Forms
	advances         func(r *http.Request, id, party int64, fresh bool) any
}

// ShowAdvances puts the advances for an order on its page.
func (h *Handler) ShowAdvances(of func(r *http.Request, id, party int64, fresh bool) any) {
	h.advances = of
}

// SetForms offers the records of the company to the forms.
func (h *Handler) SetForms(forms salesshared.Forms) { h.forms = forms }

// TaskEnqueuer submits background tasks (*asynq.Client). A nil enqueuer
// means the queue is not configured.
type TaskEnqueuer interface {
	EnqueueContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

func NewHandler(
	logger *slog.Logger,
	service *Service,
	customerService *customers.Service,
	quotationService *quotations.Service,
	productService *products.Service,
	templates *view.Engine,
	csrf *shared.CSRFManager,
	rbac rbac.Middleware,
	enqueuer TaskEnqueuer,
) *Handler {
	return &Handler{
		logger:           logger,
		service:          service,
		customerService:  customerService,
		quotationService: quotationService,
		productService:   productService,
		templates:        templates,
		csrf:             csrf,
		rbac:             rbac,
		enqueuer:         enqueuer,
	}
}

func init() {
	shared.RegisterUserSafeMessage(ErrProductNotAvailable, "A product on this order is not available to the active company.")
	shared.RegisterUserSafeMessage(ErrWarehouseNotAvailable, "The fulfillment warehouse does not belong to the active company.")
	shared.RegisterUserSafeMessage(ErrHasDeliveries, "Pesanan ini memiliki surat jalan yang belum selesai; selesaikan atau batalkan itu dahulu / This order has delivery orders under way; finish or cancel those first")
	shared.RegisterUserSafeMessage(ErrQuotationCustomerMismatch, "The quotation belongs to a different customer.")
	shared.RegisterUserSafeMessage(ErrQuotationCurrency, "Penawarannya dalam mata uang lain / The quotation is in another currency")
	shared.RegisterUserSafeMessage(ErrQuotationNotApproved, "Hanya penawaran yang disetujui dapat menjadi pesanan, dan sekali saja / Only an approved quotation can become an order, and only once")
}

// explain is what a user reads about an error.
func explain(err error) string {
	if errors.Is(err, ErrInvalidStatus) && !errors.Is(err, ErrHasDeliveries) {
		return "Status pesanan tidak mengizinkan itu / The status of the order does not allow that"
	}
	return salesshared.UserMessage(err)
}

type formErrors map[string]string

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	companyID := ident.CompanyID

	status := r.URL.Query().Get("status")
	var statusPtr *SalesOrderStatus
	if status != "" {
		if s := SalesOrderStatus(status); s.IsValid() {
			statusPtr = &s
		}
	}

	dateFrom := h.parseDate(r.URL.Query().Get("date_from"))
	dateTo := h.parseDate(r.URL.Query().Get("date_to"))

	limit, offset := shared.ParseLimitOffset(r, 50, 200)

	orders, total, err := h.service.List(r.Context(), ListSalesOrdersRequest{
		CompanyID: companyID,
		Status:    statusPtr,
		DateFrom:  dateFrom,
		DateTo:    dateTo,
		SortBy:    r.URL.Query().Get("sort"),
		SortDir:   r.URL.Query().Get("dir"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		h.logger.Error("list orders failed", "error", err)
		http.Error(w, "Failed to load orders", http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/sales/orders_list.html", map[string]any{
		"Orders": orders,
		"Total":  total,
		"Limit":  limit,
		"Offset": offset,
		"Filters": map[string]any{
			"Status":   status,
			"DateFrom": r.URL.Query().Get("date_from"),
			"DateTo":   r.URL.Query().Get("date_to"),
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
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	order, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get order failed", "error", err)
		http.Error(w, "Order not found", http.StatusNotFound)
		return
	}

	customer, _ := h.customerService.Get(r.Context(), ident.CompanyID, order.CustomerID)

	var quotation *quotations.Quotation
	if order.QuotationID != nil {
		quotation, _ = h.quotationService.Get(r.Context(), ident.CompanyID, *order.QuotationID)
	}

	data := map[string]any{
		"Order":     order,
		"Customer":  customer,
		"Quotation": quotation,
		"Emails":    customer != nil && customer.Email != nil && order.Status != SalesOrderStatusCancelled && h.may(r, shared.PermSalesOrderEdit),
		"Confirms":  h.may(r, shared.PermSalesOrderConfirm),
	}
	approved, err := h.forms.Choices.Who(r.Context(), order.ConfirmedBy)
	ended, err2 := h.forms.Choices.Who(r.Context(), order.CancelledBy)
	if err := errors.Join(err, err2); err != nil {
		h.logger.Error("people of an order", slog.Any("error", err))
	}
	data["ApprovedBy"], data["EndedBy"] = approved, ended
	if order.Status == SalesOrderStatusDraft {
		credit, err := h.service.Credit(r.Context(), order)
		if err != nil {
			h.logger.Error("credit of a customer", slog.Int64("order_id", id), slog.Any("error", err))
			data["CreditProblem"] = explain(err)
		}
		data["Credit"] = credit
		data["LetsOver"] = !order.filledInBy(ident.UserID) && h.may(r, shared.PermSalesOrderCredit)
	}
	if h.advances != nil && order.Status != SalesOrderStatusDraft {
		data["Advances"] = h.advances(r, id, order.CustomerID, order.Status != SalesOrderStatusCancelled)
	}
	h.render(w, r, "pages/sales/order_detail.html", data, http.StatusOK)
}

func (h *Handler) ShowForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	values := map[string]string{"order_date": shared.BusinessToday().Format(time.DateOnly), "customer_id": r.URL.Query().Get("customer_id")}
	h.form(w, r, ident.CompanyID, nil, values, nil, nil)
}

// form shows what is proposed or was typed, for a new order or a draft.
func (h *Handler) form(w http.ResponseWriter, r *http.Request, companyID int64, order *SalesOrder, values map[string]string, lines []salesshared.FormLine, problem error) {
	data, err := h.forms.Data(r.Context(), companyID, values, lines)
	if err != nil {
		h.logger.Error("choices of the order form", slog.Any("error", err))
	}
	status := http.StatusOK
	data["Errors"], data["Order"] = formErrors{}, order
	if order != nil {
		data["Customer"], _ = h.customerService.Get(r.Context(), companyID, order.CustomerID)
	}
	if problem != nil {
		status, data["Errors"] = http.StatusBadRequest, formErrors{"general": explain(problem)}
	}
	h.render(w, r, "pages/sales/order_form.html", data, status)
}

// typed shows a form again as it was sent, with what is wrong.
func (h *Handler) typed(w http.ResponseWriter, r *http.Request, companyID int64, order *SalesOrder, problem error) {
	h.form(w, r, companyID, order, salesshared.Typed(r.PostForm), salesshared.FormLines(r.PostForm), problem)
}

// lines reads the lines of a form; before are the products that the order had.
func (h *Handler) lines(r *http.Request, companyID int64, currency string, before ...int64) ([]CreateSalesOrderLineReq, error) {
	if !salesshared.Named(r.PostForm) {
		lines, err := h.parseSalesOrderLines(r)
		if err == nil && len(lines) == 0 {
			err = salesshared.NoLines()
		}
		return lines, err
	}
	understood, err := h.forms.Understand(r.Context(), companyID, currency, salesshared.FormLines(r.PostForm), true, before...)
	lines := make([]CreateSalesOrderLineReq, len(understood))
	for i, l := range understood {
		lines[i] = CreateSalesOrderLineReq{ProductID: l.ProductID, FulfillmentWarehouseID: l.WarehouseID, Description: l.Description, Quantity: l.Quantity, UOM: l.Unit, UnitPrice: l.Price, DiscountPercent: l.Discount, TaxPercent: l.Tax, Notes: l.Note, LineOrder: l.Number, Auto: l.Auto, Basis: prices.Basis{Reason: l.Reason}}
	}
	return lines, err
}

func (h *Handler) may(r *http.Request, permission string) bool {
	if h.rbac.Service == nil {
		return false
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("sales permissions", slog.Any("error", err))
	}
	return slices.Contains(granted, permission)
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

	customerID, err := salesshared.ParseHeaderID("customer_id", r.PostFormValue("customer_id"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}
	orderDate, err := salesshared.ParseHeaderDate("order_date", r.PostFormValue("order_date"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}
	expectedDeliveryDate, err := salesshared.ParseOptionalDate("expected_delivery_date", r.PostFormValue("expected_delivery_date"))
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	var quotationID *int64
	if qID := r.PostFormValue("quotation_id"); qID != "" {
		if id, err := strconv.ParseInt(qID, 10, 64); err == nil {
			quotationID = &id
		}
	}

	currency := strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency")))
	lines, err := h.lines(r, companyID, currency)
	if err != nil {
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	req := CreateSalesOrderRequest{
		CompanyID:            companyID,
		CustomerID:           customerID,
		QuotationID:          quotationID,
		OrderDate:            orderDate,
		ExpectedDeliveryDate: expectedDeliveryDate,
		Currency:             currency,
		Lines:                lines,
		MayPrice:             h.may(r, shared.PermSalesPriceOverride),
	}
	if n := r.PostFormValue("notes"); n != "" {
		req.Notes = &n
	}

	order, err := h.service.Create(r.Context(), req, userID)
	if err != nil {
		h.logger.Error("create order failed", "error", err)
		h.typed(w, r, ident.CompanyID, nil, err)
		return
	}

	h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(order.ID, 10), "success", "Sales order created successfully")
}

func (h *Handler) ShowEditForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	order, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	if order.Status != SalesOrderStatusDraft {
		h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "error", "Hanya draf yang dapat diubah / Only a draft can be edited")
		return
	}
	values := map[string]string{"currency": order.Currency, "order_date": order.OrderDate.Format(time.DateOnly), "notes": deref(order.Notes)}
	if order.ExpectedDeliveryDate != nil {
		values["expected_delivery_date"] = order.ExpectedDeliveryDate.Format(time.DateOnly)
	}
	lines := make([]salesshared.FormLine, len(order.Lines))
	for i, l := range order.Lines {
		lines[i] = salesshared.FormLine{Product: choices.Product{SKU: l.ProductSKU, Name: l.ProductName}.Label(), Quantity: salesshared.Number(l.Sold().Quantity), Price: salesshared.Number(l.Sold().Price),
			Discount: salesshared.Number(l.DiscountPercent), Tax: salesshared.Number(l.TaxPercent), Note: deref(l.Notes), Description: deref(l.Description), Unit: l.SoldBy()}
		lines[i].UnitOf = lines[i].Product
		salesshared.FromBasis(&lines[i], l.Basis)
		if l.FulfillmentWarehouseID != nil {
			lines[i].Warehouse = strconv.FormatInt(*l.FulfillmentWarehouseID, 10)
		}
	}
	h.form(w, r, ident.CompanyID, order, values, lines, nil)
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	if err := shared.StillAsSeen(r.Context()); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}

	req := UpdateSalesOrderRequest{ActorID: ident.UserID, MayPrice: h.may(r, shared.PermSalesPriceOverride)}

	if req.OrderDate, err = salesshared.ParseOptionalDate("order_date", r.PostFormValue("order_date")); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}
	if req.ExpectedDeliveryDate, err = salesshared.ParseOptionalDate("expected_delivery_date", r.PostFormValue("expected_delivery_date")); err != nil {
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}
	// The page sends the whole order. A program may leave out what stays, also all of the lines.
	req.Whole = salesshared.Named(r.PostForm)
	if n := r.PostFormValue("notes"); n != "" || req.Whole {
		req.Notes = &n
	}
	if req.Whole || len(r.PostForm["product_id"]) > 0 {
		order, err := h.service.Get(r.Context(), ident.CompanyID, id)
		if err != nil {
			h.renderUpdateError(w, r, ident.CompanyID, id, err)
			return
		}
		var before []int64
		for _, line := range order.Lines {
			before = append(before, line.ProductID)
		}
		lines, err := h.lines(r, ident.CompanyID, order.Currency, before...)
		if err != nil {
			h.renderUpdateError(w, r, ident.CompanyID, id, err)
			return
		}
		req.Lines = &lines
	}

	order, err := h.service.Update(r.Context(), ident.CompanyID, id, req)
	if err != nil {
		h.logger.Error("update order failed", "error", err)
		h.renderUpdateError(w, r, ident.CompanyID, id, err)
		return
	}

	h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(order.ID, 10), "success", "Sales order updated successfully")
}

func (h *Handler) ConvertFromQuotation(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid quotation ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	quotation, err := h.quotationService.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", "Quotation not found")
		return
	}
	if quotation.Status != quotations.QuotationStatusApproved {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", explain(ErrQuotationNotApproved))
		return
	}
	if len(quotation.Lines) == 0 {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", "Quotation has no line items")
		return
	}

	orderDate := shared.BusinessToday()
	if d, err := salesshared.ParseOptionalDate("order_date", r.PostFormValue("order_date")); err != nil {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", explain(err))
		return
	} else if d != nil {
		orderDate = *d
	}

	expectedDeliveryDate, err := salesshared.ParseOptionalDate("expected_delivery_date", r.PostFormValue("expected_delivery_date"))
	if err != nil {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", explain(err))
		return
	}
	fulfillmentWarehouseID, err := strconv.ParseInt(r.PostFormValue("fulfillment_warehouse_id"), 10, 64)
	if err != nil || fulfillmentWarehouseID <= 0 {
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", "Pilih gudang asal barangnya / Choose the warehouse that the goods leave from")
		return
	}

	lines := make([]CreateSalesOrderLineReq, 0, len(quotation.Lines))
	for _, line := range quotation.Lines {
		lines = append(lines, CreateSalesOrderLineReq{
			ProductID:              line.ProductID,
			FulfillmentWarehouseID: fulfillmentWarehouseID,
			Description:            line.Description,
			Quantity:               line.Quantity,
			UOM:                    line.UOM,
			UnitPrice:              line.UnitPrice,
			DiscountPercent:        line.DiscountPercent,
			TaxPercent:             line.TaxPercent,
			LineOrder:              line.LineOrder,
			Notes:                  line.Notes,
			Written:                line.Written,
			Known:                  true,
		})
	}

	req := CreateSalesOrderRequest{
		CompanyID:            ident.CompanyID,
		CustomerID:           quotation.CustomerID,
		QuotationID:          &quotation.ID,
		OrderDate:            orderDate,
		ExpectedDeliveryDate: expectedDeliveryDate,
		Currency:             quotation.Currency,
		Lines:                lines,
		Notes:                quotation.Notes,
	}

	order, err := h.service.Create(r.Context(), req, ident.UserID)
	if err != nil {
		h.logger.Error("convert quotation to order failed", "error", err, "quotation_id", id)
		h.redirectWithFlash(w, r, "/sales/quotations/"+strconv.FormatInt(id, 10), "error", explain(err))
		return
	}

	h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(order.ID, 10), "success", "Sales order created from quotation")
}

func (h *Handler) Confirm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid order ID")
		return
	}
	userID := ident.UserID

	var seen time.Time
	if text := r.PostFormValue("seen"); text != "" {
		if seen, err = time.Parse(time.RFC3339Nano, text); err != nil {
			h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "error", explain(ErrOrderChanged))
			return
		}
	}
	_, err = h.service.ConfirmWith(r.Context(), ident.CompanyID, id, userID, CreditApproval{Allowed: h.may(r, shared.PermSalesOrderCredit), Reason: r.PostFormValue("credit_reason"), Seen: seen})
	if err != nil {
		h.logger.Error("confirm order failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "error", explain(err))
		return
	}
	h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "success", "Sales order confirmed")
}

func (h *Handler) Cancel(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid order ID")
		return
	}
	userID := ident.UserID
	reason := r.PostFormValue("reason") // assuming posted via form or query? Original used form.

	_, err = h.service.Cancel(r.Context(), ident.CompanyID, id, userID, reason)
	if err != nil {
		h.logger.Error("cancel order failed", "error", err, "id", id)
		h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "error", explain(err))
		return
	}
	h.redirectWithFlash(w, r, "/sales/orders/"+strconv.FormatInt(id, 10), "success", "Pesanan dibatalkan; yang sudah dikirim tetap / The order was cancelled; what was delivered stays")
}

// EmailOrder enqueues a background job to send an order via email.
func (h *Handler) EmailOrder(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid order ID", http.StatusBadRequest)
		return
	}

	order, err := h.service.Get(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get order for email", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Failed to retrieve order")
		return
	}
	if order.Status == SalesOrderStatusCancelled {
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Pesanan ini sudah dibatalkan / This order was cancelled")
		return
	}

	customer, err := h.customerService.Get(r.Context(), ident.CompanyID, order.CustomerID)
	if err != nil {
		h.logger.Error("get customer for order email", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Failed to retrieve customer")
		return
	}
	if customer.Email == nil || strings.TrimSpace(*customer.Email) == "" {
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Customer has no email address")
		return
	}
	if h.enqueuer == nil {
		h.logger.Warn("order email requested but the task queue is not configured", slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Email delivery is not configured")
		return
	}

	// The worker reloads the order with the company and renders the PDF, so
	// the task carries ids only.
	task, err := jobs.NewSalesOrderEmailTask(jobs.SalesOrderEmailPayload{
		CompanyID:   ident.CompanyID,
		OrderID:     order.ID,
		RequestedBy: ident.UserID,
	})
	if err == nil {
		var options []asynq.Option
		if once, bad := uuid.Parse(r.PostFormValue("once")); bad == nil { // the key of the page: a double click sends one
			options = append(options, asynq.TaskID(fmt.Sprintf("sales-order-email:%d:%s", order.ID, once)))
		}
		if _, err = h.enqueuer.EnqueueContext(r.Context(), task, options...); errors.Is(err, asynq.ErrTaskIDConflict) {
			err = nil
		}
	}
	if err != nil {
		h.logger.Error("enqueue order email task", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "error", "Failed to queue email")
		return
	}

	h.redirectWithFlash(w, r, "/sales/orders/"+idStr, "success", "Email successfully queued for delivery")
}

// Helpers

// parseSalesOrderLines reads the posted line arrays. Every array must have one
// value per product_id ("line %d is incomplete" otherwise) and every value
// must parse; an error names the field and line. No product_id values means
// no lines; the caller decides whether that is allowed.
func (h *Handler) parseSalesOrderLines(r *http.Request) ([]CreateSalesOrderLineReq, error) {
	productIDs := r.PostForm["product_id"]
	warehouseIDs := r.PostForm["fulfillment_warehouse_id"]
	quantities := r.PostForm["quantity"]
	uoms := r.PostForm["uom"]
	unitPrices := r.PostForm["unit_price"]
	discountPercents := r.PostForm["discount_percent"]
	taxPercents := r.PostForm["tax_percent"]

	n := len(productIDs)
	for _, values := range [][]string{warehouseIDs, quantities, uoms, unitPrices, discountPercents, taxPercents} {
		if len(values) != n {
			return nil, salesshared.LineIncomplete(min(len(values), n) + 1)
		}
	}

	lines := make([]CreateSalesOrderLineReq, 0, n)
	for i := range productIDs {
		line := i + 1
		pid, err := salesshared.ParseFormID("product_id", line, productIDs[i])
		if err != nil {
			return nil, err
		}
		warehouseID, err := salesshared.ParseFormID("fulfillment_warehouse_id", line, warehouseIDs[i])
		if err != nil {
			return nil, err
		}
		qty, err := salesshared.ParseFormNumber("quantity", line, quantities[i], false)
		if err != nil {
			return nil, err
		}
		price, err := salesshared.ParseFormNumber("unit_price", line, unitPrices[i], false)
		if err != nil {
			return nil, err
		}
		discount, err := salesshared.ParseFormNumber("discount_percent", line, discountPercents[i], false)
		if err != nil {
			return nil, err
		}
		tax, err := salesshared.ParseFormNumber("tax_percent", line, taxPercents[i], false)
		if err != nil {
			return nil, err
		}

		lines = append(lines, CreateSalesOrderLineReq{
			ProductID:              pid,
			FulfillmentWarehouseID: warehouseID,
			Quantity:               qty,
			UOM:                    uoms[i],
			Basis:                  prices.Basis{Reason: salesshared.At(r.PostForm["price_reason"], i)},
			UnitPrice:              price,
			DiscountPercent:        discount,
			TaxPercent:             tax,
			LineOrder:              line,
		})
	}
	return lines, nil
}

// renderUpdateError shows the form of order id again as it was sent, with a 400.
func (h *Handler) renderUpdateError(w http.ResponseWriter, r *http.Request, companyID, id int64, err error) {
	o, _ := h.service.Get(r.Context(), companyID, id)
	h.typed(w, r, companyID, o, err)
}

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
		h.logger.Error("render template", slog.Any("error", err), slog.String("template", tmpl))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, url, flashType, message string) {
	sess := shared.SessionFromContext(r.Context())
	if sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: flashType, Message: message})
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func (h *Handler) parseDate(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil
	}
	return &t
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
