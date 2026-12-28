package ar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// Handler manages AR endpoints.
type Handler struct {
	logger        *slog.Logger
	service       *Service
	templates     *view.Engine
	csrf          *shared.CSRFManager
	sessions      *shared.SessionManager
	rbac          rbac.Middleware
	documents     DocumentSender
	creditNotePDF CreditNotePDFRenderer
	notifications *notifications.Dispatcher
	online        OnlinePayments
	advances      func(r *http.Request, id int64, draft bool) any
	reversals     bool
	choices       *choices.Service
}

// SetChoices lets the form for a new invoice offer customers and orders.
func (h *Handler) SetChoices(c *choices.Service) { h.choices = c }

// TakeOnlinePayments lets customers pay invoices with a provider.
func (h *Handler) TakeOnlinePayments(online OnlinePayments) { h.online = online }

// OfferReversals lets the list of payments lead to the page that takes one back.
func (h *Handler) OfferReversals() { h.reversals = true }

// ShowAdvances puts the advances that an invoice can use on its page.
func (h *Handler) ShowAdvances(of func(r *http.Request, id int64, draft bool) any) { h.advances = of }

func (h *Handler) SetNotificationDispatcher(dispatcher *notifications.Dispatcher) {
	h.notifications = dispatcher
}

// DocumentSender queues a document email and returns its recipient
// (docmail.Sender).
type DocumentSender interface {
	Send(ctx context.Context, kind jobs.DocumentKind, companyID, documentID, userID int64, once string) (string, error)
}

// NewHandler builds Handler instance.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, documents DocumentSender) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, documents: documents}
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
		r.Get("/online-payments", h.showOnlineIssues)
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
		r.Post("/invoices/{id}/credit-note", h.createOpeningNote)
	})

	// Workflow routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermFinanceAREdit))
		r.Post("/invoices/{id}/post", h.postInvoice)
		r.Post("/invoices/{id}/void", h.voidInvoice)
		r.Post("/invoices/{id}/email", h.emailInvoice)
		r.Post("/invoices/{id}/pay-online", h.initiateOnlinePayment)
		r.Post("/online-payments/{id}/settle", h.onIssue("Dicatat selesai / Noted as dealt with", func(r *http.Request, companyID, issueID, userID int64) error {
			return h.online.Settle(r.Context(), companyID, issueID, userID, r.PostFormValue("seen"), r.PostFormValue("note"))
		}))
		r.Post("/online-payments/{id}/again", h.onIssue("Dicoba lagi; hasilnya tampak dalam beberapa menit / Tried again; the result shows within a few minutes", func(r *http.Request, companyID, issueID, userID int64) error {
			return h.online.Again(r.Context(), companyID, issueID, userID, r.PostFormValue("seen"))
		}))
		// Money leaves with a refund.
		r.With(h.rbac.RequireAll(shared.PermFinanceAPPayment)).Post("/invoices/{id}/online-payments/{paymentID}/refund", h.refundOnlinePayment)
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

	data := map[string]any{"Invoice": invoice, "Online": h.onlineData(r.Context(), ident.CompanyID, invoice)}
	h.openingNote(r, ident.CompanyID, invoice, data)
	if h.advances != nil {
		data["Advances"] = h.advances(r, id, invoice.Status == ARStatusDraft)
	}
	h.render(w, r, "pages/ar/ar_invoice_detail.html", data, http.StatusOK)
}

// showCreateInvoiceForm shows the create invoice form.
func (h *Handler) showCreateInvoiceForm(w http.ResponseWriter, r *http.Request) {
	h.invoiceForm(w, r, r.URL.Query(), "", http.StatusOK)
}

func (h *Handler) mayCreate(r *http.Request) bool {
	granted, _ := h.rbac.Granted(r)
	return slices.Contains(granted, shared.PermFinanceAREdit)
}

// invoiceForm shows the form with what was entered, and what was wrong with it.
func (h *Handler) invoiceForm(w http.ResponseWriter, r *http.Request, form url.Values, wrong string, status int) {
	data := map[string]any{"Form": form}
	if wrong != "" {
		data["Errors"] = formErrors{"general": wrong}
	}
	// Whoever may only look at invoices does not learn of customers and orders here.
	if ident, ok := identity(r); ok && h.choices != nil && h.mayCreate(r) {
		customers, err := h.choices.Customers(r.Context(), ident.CompanyID)
		orders, err2 := h.choices.Documents(r.Context(), ident.CompanyID, choices.SalesOrder)
		if err := errors.Join(err, err2); err != nil {
			h.logger.Error("list customers and orders", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		data["Customers"], data["Orders"] = customers, orders
	}
	h.render(w, r, "pages/ar/ar_invoice_form.html", data, status)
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
	total, totalErr := shared.ParseMoney(r.PostFormValue("total"))
	// subtotal and tax_amount are optional: when both are absent the service
	// treats the whole total as revenue.
	subtotal, subtotalErr := shared.ParseOptionalMoney(r.PostFormValue("subtotal"))
	taxAmount, taxErr := shared.ParseOptionalMoney(r.PostFormValue("tax_amount"))
	dueDate, dueErr := time.Parse("2006-01-02", r.PostFormValue("due_date"))
	number := strings.TrimSpace(r.PostFormValue("number"))
	invalid := formErrors{}
	if totalErr != nil || subtotalErr != nil || taxErr != nil {
		invalid["general"] = "Nilai harus berupa angka biasa, misalnya 1250000.50 / Amounts must be plain numbers"
	}
	if err := errors.Join(totalErr, subtotalErr, taxErr); errors.Is(err, shared.ErrUnclearAmount) {
		invalid["general"] = shared.UserSafeMessage(shared.ErrUnclearAmount)
	}
	if dueErr != nil || dueDate.Year() < 2000 {
		invalid["general"] = "Tanggal jatuh tempo wajib diisi / A due date is required"
	}
	if strings.ContainsFunc(number, unicode.IsControl) {
		invalid["general"] = "Nomor invoice mengandung karakter yang tidak diizinkan / The invoice number has characters that are not allowed"
	}
	if order := strings.TrimSpace(r.PostFormValue("order")); order != "" && len(invalid) == 0 && h.choices != nil {
		id, customer, _, err := h.choices.Document(r.Context(), ident.CompanyID, order, choices.SalesOrder)
		switch {
		case err != nil:
			invalid["general"] = shared.UserMessage(err)
		case customer != customerID:
			invalid["general"] = "Pesanan ini milik pelanggan lain / This order is of another customer"
		}
		soID = id
	}
	if len(invalid) > 0 {
		h.invoiceForm(w, r, r.PostForm, invalid["general"], http.StatusBadRequest)
		return
	}
	userID := ident.UserID

	invoice, err := h.service.CreateARInvoice(r.Context(), ident.CompanyID, CreateARInvoiceInput{
		CustomerID: customerID,
		SOID:       soID,
		Number:     number,
		Currency:   r.PostFormValue("currency"),
		Subtotal:   subtotal,
		TaxAmount:  taxAmount,
		Total:      total,
		DueDate:    dueDate,
		CreatedBy:  userID,
	})
	if err != nil {
		h.logger.Error("create AR invoice", slog.Any("error", err))
		h.invoiceForm(w, r, r.PostForm, shared.UserSafeMessage(err), http.StatusBadRequest)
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
	if invoice, err := h.service.GetARInvoice(r.Context(), ident.CompanyID, id); err == nil && invoice != nil && invoice.OpeningID != 0 {
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", shared.UserSafeMessage(ErrOfOpening))
		return
	}

	if h.documents == nil {
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", "Email delivery is not configured")
		return
	}
	email, err := h.documents.Send(r.Context(), jobs.DocumentARInvoice, ident.CompanyID, id, ident.UserID, r.PostFormValue("once"))
	if err != nil {
		h.logger.Warn("email AR invoice", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/finance/ar/invoices/"+idStr, "success", "Invoice akan dikirim ke "+email)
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
		"Payments": payments, "Reversals": h.reversals,
	}, http.StatusOK)
}

// showCreatePaymentForm shows the create payment form.
func (h *Handler) showCreatePaymentForm(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	h.paymentForm(w, r, ident.CompanyID, url.Values{"ar_invoice_id": {r.URL.Query().Get("invoice")}}, nil)
}

// paymentForm offers the open invoices of a company, and shows after a mistake what was typed.
func (h *Handler) paymentForm(w http.ResponseWriter, r *http.Request, companyID int64, form url.Values, problem error) {
	first, _ := strconv.ParseInt(form.Get("ar_invoice_id"), 10, 64)
	open, err := h.service.OpenInvoices(r.Context(), companyID, first)
	if err != nil {
		h.logger.Error("open invoices of customers", slog.Any("error", err))
	}
	data, status := map[string]any{"Errors": formErrors{}, "Invoices": open, "Form": form, "Today": shared.BusinessToday().Format(time.DateOnly), "Surplus": h.reversals, "Banks": h.banks(r, companyID)}, http.StatusOK
	if problem != nil {
		h.logger.Error("create AR payment", slog.Any("error", problem))
		data["Errors"], status = formErrors{"general": shared.UserSafeMessage(problem)}, http.StatusBadRequest
	}
	h.render(w, r, "pages/ar/ar_payment_form.html", data, status)
}

// banks lists the bank accounts into which a payment can come.
func (h *Handler) banks(r *http.Request, companyID int64) []sqlc.ActiveBankAccountsRow {
	if h.choices == nil {
		return nil
	}
	accounts, err := h.choices.BankAccounts(r.Context(), companyID, "")
	if err != nil {
		h.logger.Error("bank accounts for a payment", slog.Any("error", err))
	}
	return accounts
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
	bankAccount, _ := strconv.ParseInt(r.PostFormValue("bank_account_id"), 10, 64)
	amount, err := shared.ParseMoney(r.PostFormValue("amount"))
	paidAt, _ := time.Parse("2006-01-02", r.PostFormValue("paid_at"))
	if paidAt.IsZero() {
		paidAt = time.Now()
	}

	// More than the invoice needs stays with the customer.
	forInvoice := amount
	if text := r.PostFormValue("allocation_amount"); h.reversals && err == nil && strings.TrimSpace(text) != "" {
		forInvoice, err = shared.ParseMoney(text)
	}

	if err == nil {
		_, err = h.service.RegisterARPayment(shared.OnceOnly(r, "customer payment"), ident.CompanyID, CreateARPaymentInput{
			Amount:    amount,
			PaidAt:    paidAt,
			Method:    r.PostFormValue("method"),
			Note:      r.PostFormValue("note"),
			CreatedBy: ident.UserID,
			Allocations: []PaymentAllocationInput{
				{ARInvoiceID: invoiceID, Amount: forInvoice},
			},
			BankAccountID: bankAccount,
		})
	}
	if errors.Is(err, shared.ErrSentTwice) { // the form again would be a new one
		h.redirectWithFlash(w, r, "/finance/ar/payments", "error", shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.paymentForm(w, r, ident.CompanyID, r.PostForm, err)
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
	day, err := shared.DayOr(r.URL.Query().Get("as_of"), time.Now())
	if err != nil {
		h.render(w, r, "pages/ar/ar_aging_report.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}, "Day": time.Now()}, http.StatusBadRequest)
		return
	}
	open, err := h.service.Aging(r.Context(), ident.CompanyID, day)
	if err != nil {
		h.logger.Error("calculate AR aging", slog.Any("error", err))
		h.render(w, r, "pages/ar/ar_aging_report.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}, "Day": day}, http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/ar/ar_aging_report.html", map[string]any{"Open": open, "Day": day}, http.StatusOK)
}

// showCustomerStatement shows what happened between the company and a customer.
func (h *Handler) showCustomerStatement(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	q, today := r.URL.Query(), time.Now()
	from, fromErr := shared.DayOr(q.Get("from"), time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC))
	to, toErr := shared.DayOr(q.Get("to"), today)
	customer, _ := strconv.ParseInt(q.Get("customer"), 10, 64)
	data, status := map[string]any{"From": from, "To": to, "Customer": customer}, http.StatusOK
	fail := func(err error, code int) {
		data["Errors"], status = formErrors{"general": shared.UserSafeMessage(err)}, code
	}
	customers, err := h.service.StatementCustomers(r.Context(), ident.CompanyID)
	switch {
	case err != nil:
		h.logger.Error("list customers for a statement", slog.Any("error", err))
		fail(err, http.StatusInternalServerError)
	case fromErr != nil || toErr != nil:
		fail(shared.ErrInvalidDay, http.StatusBadRequest)
	case customer > 0:
		statements, err := h.service.Statements(r.Context(), ident.CompanyID, customer, from, to)
		if errors.Is(err, ErrCustomerNotFound) {
			fail(err, http.StatusNotFound)
		} else if err != nil {
			h.logger.Error("get customer statement", slog.Any("error", err))
			fail(err, http.StatusInternalServerError)
		}
		data["Statements"], data["Shown"] = statements, err == nil
	}
	data["Customers"] = customers
	h.render(w, r, "pages/ar/customer_statement.html", data, status)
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
