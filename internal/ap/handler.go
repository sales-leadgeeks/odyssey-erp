package ap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler manages AP endpoints.
type Handler struct {
	logger       *slog.Logger
	service      *Service
	exceptions   exceptionWorkbenchService
	templates    *view.Engine
	csrf         *shared.CSRFManager
	sessions     *shared.SessionManager
	rbac         rbac.Middleware
	debitNotePDF DebitNotePDFRenderer
	enqueueJob   func(companyID, invoiceID, createdBy int64) error
	freight      bool
	// processInline runs matching (and, on a match, posting) for a new
	// invoice inside the create request; see SetInlineProcessor.
	processInline func(ctx context.Context, companyID, invoiceID, createdBy int64) error
	advances      func(r *http.Request, id int64, draft bool) any
	reversals     bool
	matching      bool
	withholding   bool
	choices       *choices.Service
}

// SetChoices lets the form for a new invoice offer receipts and orders by their number.
func (h *Handler) SetChoices(c *choices.Service) { h.choices = c }

// OfferMatching lets invoices lead to the page that compares them with their order.
func (h *Handler) OfferMatching() { h.matching = true }

// OfferReversals lets a payment lead to the page that takes it back.
func (h *Handler) OfferReversals() { h.reversals = true }

// ShowAdvances puts the advances that an invoice can use on its page.
func (h *Handler) ShowAdvances(of func(r *http.Request, id int64, draft bool) any) { h.advances = of }

// exceptionWorkbenchService is deliberately narrower than ExceptionService:
// the HTTP workbench only needs read, list, and terminal-resolution behavior.
// This keeps the handler testable without coupling it to a concrete database
// implementation.
type exceptionWorkbenchService interface {
	GetExceptionForCompany(context.Context, int64, int64) (APException, error)
	ListExceptionsForCompany(context.Context, int64, string, int64, int64, int, int) ([]APException, error)
	ResolveExceptionForCompanyWithComment(context.Context, int64, int64, int64, string, string) error
}

const exceptionListLimit = 100

var exceptionStatuses = map[string]struct{}{
	"":          {},
	"OPEN":      {},
	"IN_REVIEW": {},
	"RESOLVED":  {},
	"REJECTED":  {},
}

// NewHandler builds Handler instance.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware) *Handler {
	var exceptions exceptionWorkbenchService
	if service != nil && service.repo != nil {
		exceptions = NewExceptionService(service.repo)
	}
	return &Handler{logger: logger, service: service, exceptions: exceptions, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac}
}

// MountRoutes registers AP routes.
func (h *Handler) MountRoutes(r chi.Router) {
	// View routes
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("finance.ap.view"))

		r.Get("/", h.listInvoices)
		r.Get("/invoices", h.listInvoices)
		r.Get("/invoices/new", h.showCreateInvoiceForm)
		r.Get("/invoices/{id}", h.showInvoiceDetail)
		r.Get("/payments", h.listPayments)
		r.Get("/payments/new", h.showCreatePaymentForm)
		r.Get("/payments/{id}", h.showPaymentDetail)
		r.Get("/debit-notes", h.listDebitNotes)
		r.Get("/debit-notes/{id}", h.showDebitNote)
		r.Get("/debit-notes/{id}/pdf", h.debitNotePDFDownload)
		r.Get("/aging", h.showAPAgingReport)
		r.Get("/matching/{id}", h.showMatching)
		r.Get("/matching-policies", h.listMatchingPolicies)
	})

	// Exception workbench access is separate from ordinary AP access. In a
	// bounded profile the parent router also applies the active company scope;
	// RequireAny preserves that marker and therefore fails closed when scoped
	// permission lookup is unavailable.
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProcurementP2PExceptionView))
		r.Get("/exceptions", h.listExceptions)
	})

	// Create/Action routes
	r.Group(func(r chi.Router) {
		r.With(h.rbac.RequireAny("finance.ap.create")).Post("/invoices", h.createAPInvoice)
		r.With(h.rbac.RequireAny("finance.ap.create")).Post("/invoices/from-grn/{grnID}", h.createInvoiceFromGRN)
		r.With(h.rbac.RequireAny("finance.ap.create")).Post("/invoices/from-po/{poID}", h.createInvoiceFromPO)
		r.With(h.rbac.RequireAny("finance.ap.create")).Post("/matching/{id}", h.enterBill)
		r.With(h.rbac.RequireAll(shared.PermApprovalsPolicyAdmin)).Post("/matching-policies", h.addMatchingPolicy)
		r.With(h.rbac.RequireAll(shared.PermApprovalsPolicyAdmin)).Post("/matching-policies/{id}/end", h.endMatchingPolicy)
		r.With(h.rbac.RequireAny("finance.ap.post")).Post("/invoices/{id}/post", h.postInvoice)
		if h.withholding {
			r.With(h.rbac.RequireAny("finance.ap.create")).Post("/invoices/{id}/withholding", h.setWithholding)
		}
		r.With(h.rbac.RequireAny("finance.ap.void")).Post("/invoices/{id}/void", h.voidInvoice)
		r.With(h.rbac.RequireAny("finance.ap.payment")).Post("/payments", h.createAPPayment)
		r.With(h.rbac.RequireAny(shared.PermFinanceAPDebitNoteCreate)).Post("/debit-notes/from-return/{returnID}", h.createDebitNoteFromReturn)
		r.With(h.rbac.RequireAny(shared.PermFinanceAPDebitNoteCreate)).Post("/invoices/{id}/debit-note", h.createOpeningNote)
		r.With(h.rbac.RequireAny(shared.PermFinanceAPDebitNotePost)).Post("/debit-notes/{id}/post", h.postDebitNote)
		r.With(h.rbac.RequireAny(shared.PermFinanceAPDebitNoteVoid)).Post("/debit-notes/{id}/void", h.voidDebitNote)
		r.With(h.rbac.RequireAny(shared.PermProcurementP2PExceptionResolve)).Post("/exceptions/{id}/resolve", h.resolveException)
	})
}

type formErrors map[string]string

// sessionCompany returns the company the caller works in, 0 for none.
func sessionCompany(r *http.Request) int64 {
	id, _ := shared.CompanyIDFromContext(r.Context())
	return id
}

// listInvoices shows the AP invoice list.
func (h *Handler) listInvoices(w http.ResponseWriter, r *http.Request) {
	status := APInvoiceStatus(r.URL.Query().Get("status"))
	supplierIDStr := r.URL.Query().Get("supplier_id")
	var supplierID int64
	if supplierIDStr != "" {
		supplierID, _ = strconv.ParseInt(supplierIDStr, 10, 64)
	}

	invoices, err := h.service.ListAPInvoices(r.Context(), ListAPInvoicesRequest{
		CompanyID:  sessionCompany(r),
		Status:     status,
		SupplierID: supplierID,
		Limit:      100,
	})
	if err != nil {
		h.logger.Error("list AP invoices", slog.Any("error", err))
		h.render(w, r, "pages/ap/ap_invoice_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/ap/ap_invoice_list.html", map[string]any{
		"Invoices":       invoices,
		"StatusFilter":   status,
		"SupplierFilter": supplierID,
	}, http.StatusOK)
}

// showInvoiceDetail shows a single invoice with details.
func (h *Handler) showInvoiceDetail(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	invoice, err := h.service.GetAPInvoiceWithDetails(r.Context(), sessionCompany(r), id)
	if err != nil {
		h.logger.Error("get AP invoice", slog.Any("error", err), slog.Int64("id", id))
		h.invoiceForm(w, r, url.Values{}, shared.UserSafeMessage(err), http.StatusNotFound)
		return
	}

	data := map[string]any{"Invoice": invoice, "Matching": h.matching}
	h.addWithholding(r, invoice.APInvoice, data)
	h.openingNote(r, invoice.APInvoice, data)
	if h.advances != nil {
		data["Advances"] = h.advances(r, id, invoice.Status == APStatusDraft)
	}
	h.render(w, r, "pages/ap/ap_invoice_detail.html", data, http.StatusOK)
}

// showCreateInvoiceForm shows the create invoice form.
func (h *Handler) showCreateInvoiceForm(w http.ResponseWriter, r *http.Request) {
	h.invoiceForm(w, r, r.URL.Query(), "", http.StatusOK)
}

func (h *Handler) mayCreate(r *http.Request) bool {
	granted, _ := h.rbac.Granted(r)
	return slices.Contains(granted, "finance.ap.create")
}

// invoiceForm shows the form with what was entered, and what was wrong with it.
func (h *Handler) invoiceForm(w http.ResponseWriter, r *http.Request, form url.Values, wrong string, status int) {
	data := map[string]any{"Form": form}
	if wrong != "" {
		data["Errors"] = formErrors{"general": wrong}
	}
	// Whoever may only look at invoices does not learn of receipts and orders here.
	if h.choices != nil && h.mayCreate(r) {
		sources, err := h.choices.Documents(r.Context(), sessionCompany(r), choices.GoodsReceipt, choices.PurchaseOrder)
		if err != nil {
			h.logger.Error("list receipts and orders", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		data["Sources"] = sources
	}
	h.render(w, r, "pages/ap/ap_invoice_form.html", data, status)
}

// createAPInvoice handles manual invoice creation.
func (h *Handler) createAPInvoice(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	sourceType := r.PostFormValue("source_type")
	sourceIDStr := r.PostFormValue("source_id")
	if sourceType == "" {
		if r.PostFormValue("grn_id") != "" {
			sourceType = "grn"
			sourceIDStr = r.PostFormValue("grn_id")
		} else if r.PostFormValue("po_id") != "" {
			sourceType = "po"
			sourceIDStr = r.PostFormValue("po_id")
		}
	}
	sourceID, err := strconv.ParseInt(sourceIDStr, 10, 64)
	if source := r.PostFormValue("source"); source != "" && h.choices != nil {
		var kind string
		if sourceID, _, kind, err = h.choices.Document(r.Context(), sessionCompany(r), source, choices.GoodsReceipt, choices.PurchaseOrder); err != nil {
			h.invoiceForm(w, r, r.PostForm, shared.UserMessage(err), http.StatusBadRequest)
			return
		}
		sourceType = map[string]string{choices.GoodsReceipt: "grn", choices.PurchaseOrder: "po"}[kind]
	}
	if err != nil || sourceID <= 0 {
		h.invoiceForm(w, r, r.PostForm, "Tulis nomor penerimaan barang atau pesanannya / Enter the number of the goods receipt or the order", http.StatusBadRequest)
		return
	}

	dueDate, _ := time.Parse("2006-01-02", r.PostFormValue("due_date"))
	if dueDate.IsZero() {
		dueDate = time.Now().AddDate(0, 0, 30)
	}

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)
	number := r.PostFormValue("number")

	var invoice APInvoice
	switch sourceType {
	case "grn":
		invoice, err = h.service.CreateAPInvoiceFromGRN(r.Context(), CreateAPInvoiceFromGRNInput{
			CompanyID: sessionCompany(r),
			GRNID:     sourceID,
			DueDate:   dueDate,
			CreatedBy: userID,
			Number:    number,
		})
	case "po":
		invoice, err = h.service.CreateAPInvoiceFromPO(r.Context(), CreateAPInvoiceFromPOInput{
			CompanyID: sessionCompany(r),
			POID:      sourceID,
			DueDate:   dueDate,
			CreatedBy: userID,
			Number:    number,
		})
	default:
		err = fmt.Errorf("unsupported source type")
	}

	if err != nil {
		h.logger.Error("create AP invoice", slog.Any("error", err))
		h.invoiceForm(w, r, r.PostForm, shared.UserSafeMessage(err), http.StatusBadRequest)
		return
	}

	h.created(w, r, invoice)
}

// created matches a new invoice and shows it.
func (h *Handler) created(w http.ResponseWriter, r *http.Request, invoice APInvoice) {
	// Match inline first so that the user sees the result, then enqueue as the retry path.
	// The orchestrator only processes DRAFT invoices, reuses an existing run and accepts
	// only the invoice creator as actor, so the queued task is a no-op once this succeeded.
	flashKind, flashMessage := "success", "AP Invoice created"
	if h.processInline != nil {
		if err := h.processInline(r.Context(), sessionCompany(r), invoice.ID, invoice.CreatedBy); err != nil {
			h.logger.Warn("inline AP invoice matching failed; the queued task will retry", slog.Any("error", err), slog.Int64("invoice_id", invoice.ID))
			flashKind, flashMessage = "warning", "AP Invoice created; matching did not complete and will be retried in the background"
		}
	}
	if h.enqueueJob != nil {
		if err := h.enqueueJob(sessionCompany(r), invoice.ID, invoice.CreatedBy); err != nil {
			h.logger.Error("failed to enqueue AP invoice processing", slog.Any("error", err))
		}
	}
	page := "/finance/ap/invoices/"
	if h.matching { // the next step is to enter what the supplier billed
		page = "/finance/ap/matching/"
	}
	h.redirectWithFlash(w, r, page+strconv.FormatInt(invoice.ID, 10), flashKind, flashMessage)
}

// SetEnqueueJob sets the callback for enqueuing AP jobs.
func (h *Handler) SetEnqueueJob(fn func(companyID, invoiceID, createdBy int64) error) {
	h.enqueueJob = fn
}

// SetInlineProcessor sets the matching step run in the create request before
// the job is enqueued, normally (*Orchestrator).ProcessInvoice.
func (h *Handler) SetInlineProcessor(fn func(ctx context.Context, companyID, invoiceID, createdBy int64) error) {
	h.processInline = fn
}

// BillFreight creates the draft of a carrier's bill for freight charges, from the page of the first of them.
func (h *Handler) BillFreight(w http.ResponseWriter, r *http.Request, charges []int64) {
	in := CreateAPInvoiceFromFreightInput{CompanyID: sessionCompany(r), CreatedBy: getUserID(shared.SessionFromContext(r.Context())), Charges: charges, DocumentNumber: shared.CleanText(r.PostFormValue("document_number"), 100)}
	var invoice APInvoice
	due, err := shared.DayOr(r.PostFormValue("due_date"), time.Now().AddDate(0, 0, 30))
	if err == nil {
		in.DueDate = due
		invoice, err = h.service.CreateAPInvoiceFromFreight(r.Context(), in)
	}
	if err != nil {
		h.logger.Warn("bill freight", slog.Any("error", err), slog.Any("charges", charges))
		page := "/logistics/freight"
		if h.freight {
			page += "/" + strconv.FormatInt(charges[0], 10)
		}
		h.redirectWithFlash(w, r, page, "error", shared.UserSafeMessage(err))
		return
	}
	h.created(w, r, invoice)
}

// ShowsFreight says that charges have a page of their own, which v0.10-core does not serve.
func (h *Handler) ShowsFreight() { h.freight = true }

// createInvoiceFromGRN creates invoice from goods receipt.
func (h *Handler) createInvoiceFromGRN(w http.ResponseWriter, r *http.Request) {
	grnIDStr := chi.URLParam(r, "grnID")
	grnID, err := strconv.ParseInt(grnIDStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid GRN ID", http.StatusBadRequest)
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
	number := r.PostFormValue("number")

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)

	invoice, err := h.service.CreateAPInvoiceFromGRN(r.Context(), CreateAPInvoiceFromGRNInput{
		CompanyID: sessionCompany(r),
		GRNID:     grnID,
		DueDate:   dueDate,
		CreatedBy: userID,
		Number:    number,
	})
	if err != nil {
		h.logger.Error("create invoice from GRN", slog.Any("error", err), slog.Int64("grn_id", grnID))
		h.redirectWithFlash(w, r, "/procurement/grns", "error", shared.UserSafeMessage(err))
		return
	}

	h.created(w, r, invoice)
}

// createInvoiceFromPO creates invoice from purchase order.
func (h *Handler) createInvoiceFromPO(w http.ResponseWriter, r *http.Request) {
	poIDStr := chi.URLParam(r, "poID")
	poID, err := strconv.ParseInt(poIDStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid PO ID", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	dueDate, _ := time.Parse("2006-01-02", r.PostFormValue("due_date"))
	if dueDate.IsZero() {
		dueDate = time.Now().AddDate(0, 0, 30)
	}
	number := r.PostFormValue("number")

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)

	invoice, err := h.service.CreateAPInvoiceFromPO(r.Context(), CreateAPInvoiceFromPOInput{
		CompanyID: sessionCompany(r),
		POID:      poID,
		DueDate:   dueDate,
		CreatedBy: userID,
		Number:    number,
	})
	if err != nil {
		h.logger.Error("create invoice from PO", slog.Any("error", err), slog.Int64("po_id", poID))
		h.redirectWithFlash(w, r, "/procurement/pos", "error", shared.UserSafeMessage(err))
		return
	}

	h.created(w, r, invoice)
}

func (h *Handler) postInvoice(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)

	if err := h.service.PostAPInvoice(r.Context(), PostAPInvoiceInput{
		CompanyID: sessionCompany(r),
		InvoiceID: id,
		PostedBy:  userID,
	}); err != nil {
		h.logger.Error("post AP invoice", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ap/invoices/"+idStr, "error", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/finance/ap/invoices/"+idStr, "success", "Invoice posted successfully")
}

func (h *Handler) voidInvoice(w http.ResponseWriter, r *http.Request) {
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

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)
	reason := r.PostFormValue("reason")

	if err := h.service.VoidAPInvoice(r.Context(), VoidAPInvoiceInput{
		CompanyID:  sessionCompany(r),
		InvoiceID:  id,
		VoidedBy:   userID,
		VoidReason: reason,
	}); err != nil {
		h.logger.Error("void AP invoice", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/finance/ap/invoices/"+idStr, "error", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/finance/ap/invoices/"+idStr, "success", "Invoice voided")
}

func (h *Handler) listPayments(w http.ResponseWriter, r *http.Request) {
	payments, err := h.service.ListAPPayments(r.Context(), sessionCompany(r))
	if err != nil {
		h.logger.Error("list AP payments", slog.Any("error", err))
		h.render(w, r, "pages/ap/ap_payment_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	h.render(w, r, "pages/ap/ap_payment_list.html", map[string]any{
		"Payments": payments, "Reversals": h.reversals,
	}, http.StatusOK)
}

func (h *Handler) showCreatePaymentForm(w http.ResponseWriter, r *http.Request) {
	var rows []paymentRow
	if id, _ := strconv.ParseInt(r.URL.Query().Get("ap_invoice_id"), 10, 64); id > 0 {
		rows = append(rows, paymentRow{InvoiceID: id})
	}
	h.paymentForm(w, r, rows, http.StatusOK, nil)
}

func (h *Handler) showPaymentDetail(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid payment ID", http.StatusBadRequest)
		return
	}

	payment, err := h.service.GetAPPaymentWithDetails(r.Context(), sessionCompany(r), id)
	if err != nil {
		h.logger.Error("get AP payment", slog.Any("error", err), slog.Int64("id", id))
		h.render(w, r, "pages/ap/ap_payment_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusNotFound)
		return
	}

	h.render(w, r, "pages/ap/ap_payment_detail.html", map[string]any{
		"Payment": payment, "Reversals": h.reversals,
	}, http.StatusOK)
}

func (h *Handler) createAPPayment(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	supplierID, _ := strconv.ParseInt(r.PostFormValue("supplier_id"), 10, 64)
	amount, amountErr := shared.ParseOptionalMoney(r.PostFormValue("amount")) // 0 is refused by the service
	paidAt, _ := time.Parse("2006-01-02", r.PostFormValue("paid_at"))
	if paidAt.IsZero() {
		paidAt = time.Now()
	}

	sess := shared.SessionFromContext(r.Context())
	userID := getUserID(sess)

	bankAccount, _ := strconv.ParseInt(r.PostFormValue("bank_account_id"), 10, 64)
	var allocations []PaymentAllocationInput
	invoiceIDs := r.PostForm["ap_invoice_id"]
	allocationAmounts := r.PostForm["allocation_amount"]
	var rows []paymentRow
	for i := 0; i < len(invoiceIDs) && i < len(allocationAmounts); i++ {
		invoiceID, err := strconv.ParseInt(invoiceIDs[i], 10, 64)
		rows = append(rows, paymentRow{InvoiceID: invoiceID, Amount: allocationAmounts[i]})
		if err != nil || invoiceID == 0 {
			continue
		}
		allocAmount, err := shared.ParseOptionalMoney(allocationAmounts[i])
		if err != nil { // leaving it out would pay another invoice than the user meant
			amountErr = err
			break
		}
		if allocAmount <= 0 {
			continue
		}
		allocations = append(allocations, PaymentAllocationInput{
			APInvoiceID: invoiceID,
			Amount:      allocAmount,
		})
	}

	var payment APPayment
	err := amountErr
	if err == nil {
		payment, err = h.service.RegisterAPPayment(shared.OnceOnly(r, "supplier payment"), CreateAPPaymentInput{
			CompanyID:   sessionCompany(r),
			SupplierID:  supplierID,
			Amount:      amount,
			PaidAt:      paidAt,
			Method:      r.PostFormValue("method"),
			Note:        r.PostFormValue("note"),
			CreatedBy:   userID,
			Allocations: allocations,

			BankAccountID: bankAccount,
		})
	}
	if errors.Is(err, shared.ErrSentTwice) { // the form again would be a new one
		h.redirectWithFlash(w, r, "/finance/ap/payments", "error", shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.logger.Error("create AP payment", slog.Any("error", err))
		h.paymentForm(w, r, rows, http.StatusBadRequest, err)
		return
	}

	h.redirectWithFlash(w, r, "/finance/ap/payments/"+strconv.FormatInt(payment.ID, 10), "success", "Payment recorded")
}

func (h *Handler) showAPAgingReport(w http.ResponseWriter, r *http.Request) {
	day, err := shared.DayOr(r.URL.Query().Get("as_of"), time.Now())
	if err != nil {
		h.render(w, r, "pages/ap/ap_aging_report.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}, "Day": time.Now()}, http.StatusBadRequest)
		return
	}
	open, err := h.service.Aging(r.Context(), sessionCompany(r), day)
	if err != nil {
		h.logger.Error("calculate AP aging", slog.Any("error", err))
		h.render(w, r, "pages/ap/ap_aging_report.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}, "Day": day}, http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/ap/ap_aging_report.html", map[string]any{"Open": open, "Day": day}, http.StatusOK)
}

// listExceptions renders the company-scoped AP exception queue. The repository
// applies the tenant boundary in SQL before pagination; the linked-invoice
// check remains as a defense-in-depth guard for legacy records.
// Missing company identity or invoice ownership fails closed.
func (h *Handler) listExceptions(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return
	}
	if h.exceptions == nil || h.service == nil {
		h.logger.Error("AP exception workbench is not configured")
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}

	query := r.URL.Query()
	status := strings.ToUpper(strings.TrimSpace(query.Get("status")))
	if _, valid := exceptionStatuses[status]; !valid {
		http.Error(w, "Invalid exception status", http.StatusBadRequest)
		return
	}
	ownerID, err := parseExceptionFilterID(query.Get("owner_id"))
	if err != nil {
		http.Error(w, "Invalid owner ID", http.StatusBadRequest)
		return
	}
	invoiceID, err := parseExceptionFilterID(query.Get("invoice_id"))
	if err != nil {
		http.Error(w, "Invalid invoice ID", http.StatusBadRequest)
		return
	}
	number := strings.TrimSpace(query.Get("invoice"))
	var unknown string
	if number != "" && h.choices != nil {
		id, _, _, err := h.choices.Document(r.Context(), identity.CompanyID, number, choices.SupplierInvoice)
		if err != nil {
			unknown = shared.UserMessage(err)
			id = -1 // which no exception is about
		}
		invoiceID = id
	}
	offset, err := parseExceptionOffset(query.Get("offset"))
	if err != nil {
		http.Error(w, "Invalid offset", http.StatusBadRequest)
		return
	}

	exceptions, err := h.exceptions.ListExceptionsForCompany(r.Context(), identity.CompanyID, status, ownerID, invoiceID, exceptionListLimit, offset)
	if err != nil {
		h.logger.Error("list AP exceptions", slog.Any("error", err))
		h.render(w, r, "pages/ap/ap_exception_list.html", map[string]any{
			"Errors": formErrors{"general": shared.UserSafeMessage(err)},
		}, http.StatusInternalServerError)
		return
	}

	scoped := make([]APException, 0, len(exceptions))
	for _, exception := range exceptions {
		_, invoiceErr := h.service.GetAPInvoice(r.Context(), identity.CompanyID, exception.APInvoiceID)
		if errors.Is(invoiceErr, ErrInvoiceNotFound) {
			continue
		}
		if invoiceErr != nil {
			h.logger.Error("scope AP exception invoice", slog.Any("error", invoiceErr), slog.Int64("exception_id", exception.ID), slog.Int64("invoice_id", exception.APInvoiceID))
			h.render(w, r, "pages/ap/ap_exception_list.html", map[string]any{
				"Errors": formErrors{"general": shared.UserSafeMessage(invoiceErr)},
			}, http.StatusInternalServerError)
			return
		}
		scoped = append(scoped, exception)
	}

	h.render(w, r, "pages/ap/ap_exception_list.html", map[string]any{
		"Exceptions":    scoped,
		"StatusFilter":  status,
		"OwnerFilter":   ownerID,
		"InvoiceFilter": invoiceID,
		"InvoiceNumber": number,
		"Errors":        formErrors{"general": unknown},
		"Offset":        offset,
	}, http.StatusOK)
}

// resolveException performs only terminal transitions exposed by the
// workbench. The service repeats the validation so non-HTTP callers cannot
// update an exception to an arbitrary status.
func (h *Handler) resolveException(w http.ResponseWriter, r *http.Request) {
	id, err := parsePositiveID(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "Invalid exception ID", http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	resolution := strings.ToUpper(strings.TrimSpace(r.PostFormValue("resolution")))
	if resolution != "RESOLVED" && resolution != "REJECTED" {
		http.Error(w, "Invalid exception resolution", http.StatusBadRequest)
		return
	}
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return
	}
	if h.exceptions == nil || h.service == nil {
		h.logger.Error("AP exception workbench is not configured")
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}

	exception, err := h.exceptions.GetExceptionForCompany(r.Context(), identity.CompanyID, id)
	if err != nil {
		h.logger.Error("get AP exception for resolution", slog.Any("error", err), slog.Int64("exception_id", id))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	_, err = h.service.GetAPInvoice(r.Context(), identity.CompanyID, exception.APInvoiceID)
	if errors.Is(err, ErrInvoiceNotFound) {
		// Do not reveal whether another company's exception exists.
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("scope AP exception resolution", slog.Any("error", err), slog.Int64("exception_id", id), slog.Int64("invoice_id", exception.APInvoiceID))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	resolveErr := h.exceptions.ResolveExceptionForCompanyWithComment(r.Context(), identity.CompanyID, id, identity.UserID, resolution, strings.TrimSpace(r.PostFormValue("comment")))
	page := "/finance/ap/exceptions"
	if from, _ := strconv.ParseInt(r.PostFormValue("invoice_id"), 10, 64); from == exception.APInvoiceID {
		page = "/finance/ap/matching/" + strconv.FormatInt(from, 10) // where it was decided
	}
	if resolveErr != nil {
		h.logger.Error("resolve AP exception", slog.Any("error", resolveErr), slog.Int64("exception_id", id))
		h.redirectWithFlash(w, r, page, "error", shared.UserSafeMessage(resolveErr))
		return
	}
	h.redirectWithFlash(w, r, page, "success", "AP exception updated")
}

func parseExceptionFilterID(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return parsePositiveID(raw)
}

func parseExceptionOffset(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("offset must be zero or greater")
	}
	return offset, nil
}

func parsePositiveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("id must be positive")
	}
	return id, nil
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       "Accounts Payable",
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

func getUserID(sess *shared.Session) int64 {
	if sess == nil || sess.User() == "" {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}
