package procurement

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// Handler manages procurement endpoints.
type Handler struct {
	logger      *slog.Logger
	service     *Service
	templates   *view.Engine
	csrf        *shared.CSRFManager
	sessions    *shared.SessionManager
	rbac        rbac.Middleware
	documents   DocumentSender
	sourcing    *SourcingService
	contracts   *ContractService
	scorecards  *ScorecardService
	choices     *choices.Service
	documentsOf *Repository
	details     bool
}

// SetForms gives the pages what they offer to choose from, and the documents they show.
func (h *Handler) SetForms(offered *choices.Service, repository *Repository) {
	h.choices, h.documentsOf = offered, repository
}

// OfferOrderPages lets each order have a page of its own.
func (h *Handler) OfferOrderPages() { h.details = true }

// receiptPage is where a goods receipt is shown: v0.10-core has only the list.
func (h *Handler) receiptPage(id int64) string {
	if !h.details {
		return "/procurement/grns"
	}
	return "/procurement/grns/" + strconv.FormatInt(id, 10)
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

// SetSourcingService enables RFQ-to-award routes without changing the
// established handler constructor used by existing callers and tests.
func (h *Handler) SetSourcingService(service *SourcingService) { h.sourcing = service }

// SetContractService enables supplier contract routes.
func (h *Handler) SetContractService(service *ContractService) { h.contracts = service }

// SetScorecardService enables supplier scorecard routes.
func (h *Handler) SetScorecardService(service *ScorecardService) { h.scorecards = service }

// MountRoutes registers procurement routes.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("procurement.view"))
		r.Get("/prs", h.showRequests)
		r.Get("/pos", h.handleListPOs)
		r.Get("/pos/new", h.newOrder)
		r.Get("/grns", h.handleListGRNs)
		r.Get("/grns/new", h.newReceipt)
		r.Get("/grns/{id}", h.showGRN)
		if h.details {
			r.Get("/pos/{id}", h.showOrder)
			r.Get("/returns", h.listReturns)
			r.Get("/returns/{id}", h.showReturn)
		}
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.edit"))
		r.Post("/prs", h.createRequest)
		r.Post("/prs/{id}/submit", h.submitRequest)
		r.Post("/pos", h.createOrder)
		r.Post("/pos/{id}/submit", h.orderAction("Pesanan diajukan / The order was submitted", func(r *http.Request, id int64) error {
			return h.service.SubmitPurchaseOrder(r.Context(), currentCompany(r), id, currentUser(r))
		}))
		r.Post("/pos/{id}/approve", h.orderAction("Pesanan disetujui / The order was approved", func(r *http.Request, id int64) error {
			return h.service.ApprovePurchaseOrder(r.Context(), currentCompany(r), id, currentUser(r))
		}))
		r.Post("/pos/{id}/email", h.emailPO)
		r.Post("/grns", h.createReceipt)
		r.Post("/grns/{id}/post", h.postGRN)
		if h.details {
			r.Get("/pos/{id}/edit", h.editOrder)
			r.Post("/pos/{id}/edit", h.saveOrder)
			r.Post("/pos/{id}/reject", h.orderAction("Pesanan ditolak / The order was rejected", func(r *http.Request, id int64) error {
				return h.service.RejectPurchaseOrder(r.Context(), currentCompany(r), id, currentUser(r), r.PostFormValue("note"))
			}))
			r.Post("/pos/{id}/cancel", h.orderAction("Pesanan dibatalkan / The order was cancelled", func(r *http.Request, id int64) error {
				return h.service.CancelPurchaseOrder(r.Context(), currentCompany(r), id)
			}))
			r.Post("/grns/{id}/cancel", h.cancelReceipt)
			r.Get("/grns/{id}/return", h.newReturn)
			r.Post("/grns/{id}/return", h.createReturn)
			r.Post("/returns/{id}/confirm", h.returnAction("Barang keluar dari stok / The goods have left the stock", h.service.ConfirmGoodsReturnGRN))
			r.Post("/returns/{id}/cancel", h.returnAction("Pengembalian dibatalkan / The return was cancelled", h.service.CancelGoodsReturnGRN))
			r.Post("/pos/{id}/close", h.orderAction("Pesanan ditutup / The order was closed", func(r *http.Request, id int64) error {
				return h.service.ClosePurchaseOrder(r.Context(), currentCompany(r), id)
			}))
		}
	})
	r.Group(func(r chi.Router) { // it is kept, for whoever awards later
		r.Use(h.rbac.RequireAny(shared.PermProcurementRFQManage, shared.PermProcurementRFQAward))
		r.Post("/rfqs/{id}/comparison", h.compareRFQ)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermProcurementRFQManage))
		r.Post("/rfqs", h.createRFQ)
		r.Post("/rfqs/{id}/issue", h.issueRFQ)
		r.Post("/rfqs/{id}/close", h.closeRFQ)
		r.Post("/rfq-bids", h.createBid)
		r.Post("/rfq-bids/{id}/submit", h.submitBid)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermProcurementRFQAward))
		r.Post("/rfq-awards", h.createAward)
		r.Post("/rfq-awards/{id}/submit", h.submitAward)
	})

	// Phase 3: Supplier Contracts and Scorecards
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProcurementContractView))
		r.Get("/contracts", h.listContracts)
		r.Get("/contracts/{id}", h.getContract)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.contract.create"))
		r.Post("/contracts", h.createContract)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.contract.approve"))
		r.Post("/contracts/{id}/approve", h.approveContract)
		r.Post("/contracts/{id}/reject", h.rejectContract)
		r.Post("/contracts/{id}/terminate", h.terminateContract)
	})

	// Supplier Scorecards
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("procurement.supplier_rating.view"))
		r.Get("/scorecards/{id}", h.getScorecard)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.supplier_rating.create"))
		r.Post("/scorecards", h.createScorecard)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.supplier_rating.publish"))
		r.Post("/scorecards/{id}/publish", h.publishScorecard)
	})

	// PO Variances
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny("procurement.variance.view"))
		r.Get("/variances", h.listPendingVariances)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.variance.approve"))
		r.Post("/variances", h.createPOVariance)
		r.Post("/variances/{id}/approve", h.approvePOVariance)
	})
}

func (h *Handler) handleListPOs(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	supplierID, _ := strconv.ParseInt(r.URL.Query().Get("supplier_id"), 10, 64)
	filters := ListFilters{
		CompanyID:  companyID,
		Status:     r.URL.Query().Get("status"),
		SupplierID: supplierID,
		Search:     r.URL.Query().Get("search"),
		SortBy:     r.URL.Query().Get("sort"),
		SortDir:    r.URL.Query().Get("dir"),
	}
	items, total, err := h.service.ListPOs(r.Context(), limit, offset, filters)
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("list POs", slog.Any("error", err))
		http.Error(w, "Failed to load purchase orders", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/procurement/pos_list.html", map[string]any{
		"POs":     items,
		"Total":   total,
		"Limit":   limit,
		"Offset":  offset,
		"Filters": filters,
		"Details": h.details,
	}, http.StatusOK)
}

func (h *Handler) handleListGRNs(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	supplierID, _ := strconv.ParseInt(r.URL.Query().Get("supplier_id"), 10, 64)
	filters := ListFilters{
		CompanyID:  companyID,
		Status:     r.URL.Query().Get("status"),
		SupplierID: supplierID,
		Search:     r.URL.Query().Get("search"),
		SortBy:     r.URL.Query().Get("sort"),
		SortDir:    r.URL.Query().Get("dir"),
	}
	items, total, err := h.service.ListGRNs(r.Context(), limit, offset, filters)
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("list GRNs", slog.Any("error", err))
		http.Error(w, "Failed to load goods receipts", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/procurement/grns_list.html", map[string]any{
		"GRNs":    items,
		"Returns": h.details,
		"Total":   total,
		"Limit":   limit,
		"Offset":  offset,
		"Filters": filters,
	}, http.StatusOK)
}

func currentCompany(r *http.Request) int64 {
	if r == nil {
		return 0
	}
	id, ok := shared.CompanyIDFromContext(r.Context())
	if !ok {
		return 0
	}
	return id
}

// requireCompany is the HTTP boundary for procurement's legacy service
// contract. Every browser-facing detail or transition path must carry the
// authenticated active company; worker callers do not pass through handlers
// and retain their explicit context-free service contract.
func requireCompany(w http.ResponseWriter, r *http.Request) (int64, bool) {
	if r == nil {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return 0, false
	}
	companyID, ok := shared.CompanyIDFromContext(r.Context())
	if !ok {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return 0, false
	}
	return companyID, true
}

// writeCompanyScopeError prevents a tenant mismatch from being rendered as a
// normal validation error. A missing identity is forbidden; a document of another
// company is a missing document to the browser.
func writeCompanyScopeError(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, ErrCompanyScopeRequired) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return true
	}
	if errors.Is(err, ErrCompanyScopeMismatch) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrGoodsReturnNotFound) {
		http.NotFound(w, r)
		return true
	}
	return false
}

// emailPO enqueues a background job to send a PO via email.
func (h *Handler) emailPO(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid PO ID", http.StatusBadRequest)
		return
	}

	po, _, err := h.service.GetPOWithLines(r.Context(), companyID, id)
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("get PO for email", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, h.orderPage(id), "error", "Failed to retrieve PO")
		return
	}

	if h.documents == nil {
		h.redirectWithFlash(w, r, h.orderPage(id), "error", "Email delivery is not configured")
		return
	}
	email, err := h.documents.Send(r.Context(), jobs.DocumentPurchaseOrder, po.CompanyID, id, currentUser(r), r.PostFormValue("once"))
	if err != nil {
		h.logger.Warn("email PO", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, h.orderPage(id), "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, h.orderPage(id), "success", "PO "+po.Number+" akan dikirim ke "+email)
}

// showGRN shows a goods receipt and lets it be posted while it is a draft.
func (h *Handler) showGRN(w http.ResponseWriter, r *http.Request) {
	h.grnPage(w, r, "", http.StatusOK)
}

func (h *Handler) grnPage(w http.ResponseWriter, r *http.Request, problem string, status int) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	doc, err := h.service.GRNDocument(r.Context(), companyID, id)
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("show GRN", slog.Any("error", err), slog.Int64("id", id))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("GRN permissions", slog.Any("error", err))
	}
	h.render(w, r, "pages/procurement/grn_detail.html", map[string]any{
		"GRN": doc.GRN, "Lines": doc.Lines, "Supplier": doc.Supplier, "Warehouse": doc.Warehouse, "PONumber": doc.PONumber,
		"Currency": doc.Currency, "Rate": doc.Rate, "Problem": problem,
		"CanPost": doc.GRN.Status == GRNStatusDraft && slices.Contains(granted, "procurement.edit"), "CanCancel": h.details,
		"PDF":       map[bool]string{true: "/report/grn/pdf?" + url.Values{"number": {doc.GRN.Number}}.Encode()}[slices.Contains(granted, shared.PermReportView)],
		"CanReturn": h.details && doc.GRN.Status == GRNStatusPosted && doc.GRN.CompanyID != 0 && len(doc.Lines) > 0 && slices.Contains(granted, "procurement.edit"), "Returns": h.returnsOf(r, companyID, id),
	}, status)
}

func (h *Handler) postGRN(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.PostGoodsReceipt(r.Context(), companyID, id); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("post GRN", slog.Any("error", err), slog.Int64("id", id))
		h.grnPage(w, r, shared.UserSafeMessage(err), http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, h.receiptPage(id), "success", "GRN diposting")
}

func (h *Handler) cancelReceipt(w http.ResponseWriter, r *http.Request) {
	companyID, ok := requireCompany(w, r)
	if !ok {
		return
	}
	id := number(chi.URLParam(r, "id"))
	page := "/procurement/grns/" + strconv.FormatInt(id, 10)
	if err := h.service.CancelGoodsReceipt(r.Context(), companyID, id); err != nil {
		if !writeCompanyScopeError(w, r, err) {
			h.redirectWithFlash(w, r, page, "error", message(err))
		}
		return
	}
	h.redirectWithFlash(w, r, page, "success", "Penerimaan dibatalkan; barangnya dapat diterima lagi / The receipt was cancelled; its goods can be received again")
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{Title: "Procurement", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: data}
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

func currentUser(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}
