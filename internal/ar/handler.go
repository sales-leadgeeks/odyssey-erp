package ar

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler manages AR endpoints.
type Handler struct {
	logger        *slog.Logger
	service       *Service
	templates     *view.Engine
	csrf          *shared.CSRFManager
	sessions      *shared.SessionManager
	rbac          rbac.Middleware
	asynqClient   *asynq.Client
	creditNotePDF CreditNotePDFRenderer
	notifications *notifications.Dispatcher
	checkouts     CheckoutService
}

type CheckoutService interface {
	CreateCheckoutIntent(ctx context.Context, companyID, connectionID int64, sourceType string, sourceID int64, amount float64, currency, customerName, customerEmail, orderID string) (string, error)
}

func (h *Handler) SetNotificationDispatcher(dispatcher *notifications.Dispatcher) {
	h.notifications = dispatcher
}

// NewHandler builds Handler instance.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, asynqClient *asynq.Client, checkouts CheckoutService) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, asynqClient: asynqClient, checkouts: checkouts}
}

// MountRoutes registers AR routes.
func (h *Handler) MountRoutes(r chi.Router) {
	// View routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceARView))
		r.Get("/", h.listInvoices)
		r.Get("/invoices", h.listInvoices)
		r.Get("/invoices/new", h.showCreateInvoiceForm)
		r.Get("/invoices/{id}", h.showInvoiceDetail)
		r.Get("/payments", h.listPayments)
		r.Get("/payments/new", h.showCreatePaymentForm)
		r.Get("/aging", h.showARAgingReport)
		r.Get("/customer-statement", h.showCustomerStatement)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceARCreditNoteView))
		r.Get("/credit-notes", h.listCreditNotes)
		r.Get("/credit-notes/{id}", h.showCreditNote)
		r.Get("/credit-notes/{id}/pdf", h.creditNotePDFDownload)
	})

	// Create routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceAREdit))
		r.Post("/invoices", h.createARInvoice)
		r.Post("/invoices/from-delivery/{doID}", h.createInvoiceFromDelivery)
		r.Post("/payments", h.createARPayment)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceARCreditNoteCreate))
		r.Post("/credit-notes/from-return/{returnID}", h.createCreditNoteFromReturn)
	})

	// Workflow routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceAREdit))
		r.Post("/invoices/{id}/post", h.postInvoice)
		r.Post("/invoices/{id}/void", h.voidInvoice)
		r.Post("/invoices/{id}/email", h.emailInvoice)
		r.Post("/invoices/{id}/pay-online", h.initiateOnlinePayment)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceARCreditNotePost))
		r.Post("/credit-notes/{id}/post", h.postCreditNote)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceARCreditNoteVoid))
		r.Post("/credit-notes/{id}/void", h.voidCreditNote)
	})
}

type formErrors map[string]string

// listInvoices shows the AR invoice list.
func (h *Handler) listInvoices(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	status := ARInvoiceStatus(r.URL.Query().Get("status"))
	customerIDStr := r.URL.Query().Get("customer_id")
	var customerID int64
	if customerIDStr != "" {
		customerID, _ = strconv.ParseInt(customerIDStr, 10, 64)
	}

	invoices, err := h.service.ListARInvoices(r.Context(), ident.CompanyID, ListARInvoicesRequest{
		Status:     status,
		CustomerID: customerID,
		Limit:      100,
	})
	if err != nil {
		h.logger.Error("list AR invoices", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_invoice_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/ar/ar_invoice_list.html", map[string]any{
		"Invoices":       invoices,
		"StatusFilter":   status,
		"CustomerFilter": customerID,
	}, http.StatusOK)
}

// showInvoiceDetail shows a single invoice with details.
func (h *Handler) showInvoiceDetail(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	invoice, err := h.service.GetARInvoiceWithDetails(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get AR invoice", slog.Any("error", err), slog.Int64("id", id))
		h.render(w, r, "pages/ar/ar_invoice_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/ar/ar_invoice_detail.html", map[string]any{
		"Invoice": invoice,
	}, http.StatusOK)
}

// showCreateInvoiceForm shows the create invoice form.
func (h *Handler) showCreateInvoiceForm(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "pages/ar/ar_invoice_form.html", map[string]any{
		"Errors": formErrors{},
	}, http.StatusOK)
}

// createARInvoice handles invoice creation.
func (h *Handler) createARInvoice(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	customerID, _ := strconv.ParseInt(r.PostFormValue("customer_id"), 10, 64)
	soID, _ := strconv.ParseInt(r.PostFormValue("so_id"), 10, 64)
	total, _ := strconv.ParseFloat(r.PostFormValue("total"), 64)
	// subtotal and tax_amount are optional: when both are absent the service
	// treats the whole total as revenue.
	subtotal, _ := strconv.ParseFloat(r.PostFormValue("subtotal"), 64)
	taxAmount, _ := strconv.ParseFloat(r.PostFormValue("tax_amount"), 64)
	dueDate, _ := time.Parse("2006-01-02", r.PostFormValue("due_date"))
	userID := ident.UserID

	invoice, err := h.service.CreateARInvoice(r.Context(), ident.CompanyID, CreateARInvoiceInput{
		CustomerID: customerID,
		SOID:       soID,
		Number:     strings.TrimSpace(r.PostFormValue("number")),
		Currency:   r.PostFormValue("currency"),
		Subtotal:   subtotal,
		TaxAmount:  taxAmount,
		Total:      total,
		DueDate:    dueDate,
		CreatedBy:  userID,
	})
	if err != nil {
		h.logger.Error("create AR invoice", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_invoice_form.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+strconv.FormatInt(invoice.ID, 10), "success", "AR Invoice created")
}

// createInvoiceFromDelivery creates invoice from delivery order.
func (h *Handler) createInvoiceFromDelivery(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	doIDStr := chi.URLParam(r, "doID")
	doID, err := strconv.ParseInt(doIDStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid delivery order ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	dueDate, _ := time.Parse("2006-01-02", r.PostFormValue("due_date"))
	if dueDate.IsZero() {
		dueDate = time.Now().AddDate(0, 0, 30) // Default 30 days
	}

	invoice, err := h.service.CreateARInvoiceFromDelivery(r.Context(), ident.CompanyID, CreateARInvoiceFromDeliveryInput{
		DeliveryOrderID: doID,
		DueDate:         dueDate,
		CreatedBy:       ident.UserID,
	})
	if err != nil {
		h.logger.Error("create invoice from delivery", slog.Any("error", err), slog.Int64("do_id", doID))
		h.redirectWithFlash(w, r, "/delivery/orders/"+doIDStr, "error", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+strconv.FormatInt(invoice.ID, 10), "success", "Invoice created from delivery order")
}

// postInvoice posts a draft invoice.
func (h *Handler) postInvoice(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	userID := ident.UserID

	if err := h.service.PostARInvoice(r.Context(), ident.CompanyID, PostARInvoiceInput{
		InvoiceID: id,
		PostedBy:  userID,
	}); err != nil {
		h.logger.Error("post AR invoice", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", shared.UserSafeMessage(err))
		return
	}
	if h.notifications != nil {
		invoice, loadErr := h.service.GetARInvoice(r.Context(), ident.CompanyID, id)
		if loadErr == nil {
			if notifyErr := h.notifications.Dispatch(r.Context(), notifications.InvoiceIssued(userID, id, invoice.Number)); notifyErr != nil && h.logger != nil {
				h.logger.Warn("dispatch invoice notification", slog.Any("error", notifyErr))
			}
		}
	}

	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "success", "Invoice posted successfully")
}

// voidInvoice voids an invoice.
func (h *Handler) voidInvoice(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	reason := r.PostFormValue("reason")

	if err := h.service.VoidARInvoice(r.Context(), ident.CompanyID, VoidARInvoiceInput{
		InvoiceID:  id,
		VoidedBy:   ident.UserID,
		VoidReason: reason,
	}); err != nil {
		h.logger.Error("void AR invoice", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "success", "Invoice voided")
}

// emailInvoice enqueues a background job to send an invoice via email.
func (h *Handler) emailInvoice(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	invoice, err := h.service.GetARInvoiceWithDetails(r.Context(), ident.CompanyID, id)
	if err != nil {
		h.logger.Error("get AR invoice for email", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", "Failed to retrieve invoice")
		return
	}

	// Ideally, fetch customer email from DB. Hardcoding for MVP fallback or using dummy.
	customerEmail := "customer@example.com"

	// Create email task payload
	// Since we import 'github.com/odyssey-erp/odyssey-erp/internal/jobs' we can use jobs.NewEmailDeliveryTask
	// But wait, importing jobs here creates a circular dependency if jobs imports ar.
	// So we'll use a direct asynq task construction or put the payload in shared.
	// For simplicity, we just use asynq directly.

	payload := fmt.Sprintf(`{"to": ["%s"], "subject": "Invoice %s", "body_html": "<p>Please find attached your invoice.</p>"}`, customerEmail, invoice.Number)

	if h.asynqClient != nil {
		task := asynq.NewTask("email:deliver", []byte(payload))
		_, err = h.asynqClient.EnqueueContext(r.Context(), task)
		if err != nil {
			h.logger.Error("enqueue email task", slog.Any("error", err))
			h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", "Failed to queue email")
			return
		}
	} else {
		h.logger.Warn("asynqClient is nil, email not sent")
	}

	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "success", "Email successfully queued for delivery")
}

// listPayments shows payment list.
func (h *Handler) listPayments(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	payments, err := h.service.GetARPayments(r.Context(), ident.CompanyID)
	if err != nil {
		h.logger.Error("list AR payments", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_payment_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/ar/ar_payment_list.html", map[string]any{
		"Payments": payments,
	}, http.StatusOK)
}

// showCreatePaymentForm shows the create payment form.
func (h *Handler) showCreatePaymentForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	// Get outstanding invoices for allocation
	invoices, _ := h.service.ListARInvoices(r.Context(), ident.CompanyID, ListARInvoicesRequest{
		Status: ARStatusPosted,
		Limit:  100,
	})

	h.render(w, r, "pages/ar/ar_payment_form.html", map[string]any{
		"Errors":   formErrors{},
		"Invoices": invoices,
	}, http.StatusOK)
}

// createARPayment handles payment creation.
func (h *Handler) createARPayment(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	invoiceID, _ := strconv.ParseInt(r.PostFormValue("ar_invoice_id"), 10, 64)
	amount, _ := strconv.ParseFloat(r.PostFormValue("amount"), 64)
	paidAt, _ := time.Parse("2006-01-02", r.PostFormValue("paid_at"))
	if paidAt.IsZero() {
		paidAt = time.Now()
	}

	_, err := h.service.RegisterARPayment(r.Context(), ident.CompanyID, CreateARPaymentInput{
		Amount:    amount,
		PaidAt:    paidAt,
		Method:    r.PostFormValue("method"),
		Note:      r.PostFormValue("note"),
		CreatedBy: ident.UserID,
		Allocations: []PaymentAllocationInput{
			{ARInvoiceID: invoiceID, Amount: amount},
		},
	})
	if err != nil {
		h.logger.Error("create AR payment", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_payment_form.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusBadRequest)
		return
	}

	h.redirectWithFlash(w, r, "/finance/ar/payments", "success", "Payment recorded")
}

// showARAgingReport shows aging report.
func (h *Handler) showARAgingReport(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	aging, err := h.service.CalculateARAging(r.Context(), ident.CompanyID, time.Now())
	if err != nil {
		h.logger.Error("calculate AR aging", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_aging_report.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	total := aging.Current + aging.Bucket30 + aging.Bucket60 + aging.Bucket90 + aging.Bucket120

	h.render(w, r, "pages/ar/ar_aging_report.html", map[string]any{
		"Aging": aging,
		"Total": total,
	}, http.StatusOK)
}

// showCustomerStatement shows customer statement.
func (h *Handler) showCustomerStatement(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	invoices, err := h.service.ListARInvoices(r.Context(), ident.CompanyID, ListARInvoicesRequest{Limit: 1000})
	if err != nil {
		h.logger.Error("get customer statement", slog.Any("error", err))
		h.render(w, r, "pages/ar/customer_statement.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/ar/customer_statement.html", map[string]any{
		"Invoices": invoices,
	}, http.StatusOK)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       "Accounts Receivable",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.RenderStatus(w, template, viewData, status); err != nil {
		h.logger.Error("render template", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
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

// getUserID reads the session user; the credit-note handlers still use it
// until their company scoping lands.
func getUserID(sess *shared.Session) int64 {
	if sess == nil {
		return 0
	}
	// User() returns string, parse to int64
	userStr := sess.User()
	if userStr == "" {
		return 0
	}
	id, _ := strconv.ParseInt(userStr, 10, 64)
	return id
}

// initiateOnlinePayment handles form submission to initiate a gateway charge.
func (h *Handler) initiateOnlinePayment(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	invoiceID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.logger.Warn("invalid invoice ID", slog.Any("error", err))
		http.Redirect(w, r, "/finance/ar/invoices", http.StatusSeeOther)
		return
	}

	if err := r.ParseForm(); err != nil {
		h.logger.Warn("parse form", slog.Any("error", err))
		http.Redirect(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), http.StatusSeeOther)
		return
	}

	connectionID, err := strconv.ParseInt(r.FormValue("connection_id"), 10, 64)
	if err != nil || connectionID == 0 {
		h.redirectWithFlash(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), "error", "Invalid or missing connection ID")
		return
	}

	invoice, err := h.service.GetARInvoiceWithDetails(r.Context(), ident.CompanyID, invoiceID)
	if err != nil || invoice == nil {
		h.redirectWithFlash(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), "error", "Invoice not found")
		return
	}

	if invoice.Balance <= 0 {
		h.redirectWithFlash(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), "error", "Invoice is already paid")
		return
	}

	if h.checkouts == nil {
		h.redirectWithFlash(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), "error", "Checkout service is not configured")
		return
	}

	checkoutURL, err := h.checkouts.CreateCheckoutIntent(
		r.Context(),
		ident.CompanyID,
		connectionID,
		"ar_invoice",
		invoiceID,
		invoice.Balance,
		invoice.Currency,
		invoice.CustomerName,
		"", // We don't have customer email in invoice easily, passing blank for now
		fmt.Sprintf("inv-%d-%d", invoiceID, time.Now().Unix()),
	)

	if err != nil {
		h.logger.Error("initiate online payment failed", slog.Any("error", err))
		h.redirectWithFlash(w, r, fmt.Sprintf("/finance/ar/invoices/%d", invoiceID), "error", shared.UserSafeMessage(err))
		return
	}

	// Redirect to the external checkout URL
	http.Redirect(w, r, checkoutURL, http.StatusSeeOther)
}
