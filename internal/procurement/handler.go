package procurement

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// Handler manages procurement endpoints.
type Handler struct {
	logger     *slog.Logger
	service    *Service
	templates  *view.Engine
	csrf       *shared.CSRFManager
	sessions   *shared.SessionManager
	rbac       rbac.Middleware
	documents  DocumentSender
	sourcing   *SourcingService
	contracts  *ContractService
	scorecards *ScorecardService
}

// DocumentSender queues a document email and returns its recipient
// (docmail.Sender).
type DocumentSender interface {
	Send(ctx context.Context, kind jobs.DocumentKind, companyID, documentID, userID int64) (string, error)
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
		r.Get("/prs", h.showPRForm)
		r.Get("/pos", h.handleListPOs)
		r.Get("/pos/new", h.showPOForm)
		r.Get("/grns", h.handleListGRNs)
		r.Get("/grns/new", h.showGRNForm)
		r.Get("/grns/{id}", h.showGRN)

	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll("procurement.edit"))
		r.Post("/prs", h.createPR)
		r.Post("/prs/{id}/submit", h.submitPR)
		r.Post("/pos", h.createPO)
		r.Post("/pos/{id}/submit", h.submitPO)
		r.Post("/pos/{id}/approve", h.approvePO)
		r.Post("/pos/{id}/email", h.emailPO)
		r.Post("/grns", h.createGRN)
		r.Post("/grns/{id}/post", h.postGRN)

	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProcurementRFQView))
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

type formErrors map[string]string

func (h *Handler) showPRForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	productID, _ := strconv.ParseInt(r.URL.Query().Get("product_id"), 10, 64)
	qty, _ := shared.ParseOptionalAmount(r.URL.Query().Get("qty"))

	h.render(w, r, "pages/procurement/pr_form.html", map[string]any{
		"Errors":    formErrors{},
		"ProductID": productID,
		"Qty":       qty,
	}, http.StatusOK)
}

func (h *Handler) showPOForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	h.render(w, r, "pages/procurement/po_form.html", map[string]any{"Errors": formErrors{}}, http.StatusOK)
}

func (h *Handler) showGRNForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	h.render(w, r, "pages/procurement/grn_form.html", map[string]any{"Errors": formErrors{}}, http.StatusOK)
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
		"Total":   total,
		"Limit":   limit,
		"Offset":  offset,
		"Filters": filters,
	}, http.StatusOK)
}

func (h *Handler) createPR(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	lines := []PRLineInput{}
	productIDs := r.PostForm["product_id"]
	qtys := r.PostForm["qty"]
	for i := range productIDs {
		pid, _ := strconv.ParseInt(productIDs[i], 10, 64)
		qty, err := lineNumber(qtys, i)
		if err != nil {
			h.render(w, r, "pages/procurement/pr_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
			return
		}
		if pid == 0 || qty <= 0 {
			continue
		}
		lines = append(lines, PRLineInput{ProductID: pid, Qty: qty})
	}
	reqBy, _ := strconv.ParseInt(r.PostFormValue("request_by"), 10, 64)
	supplierID, _ := strconv.ParseInt(r.PostFormValue("supplier_id"), 10, 64)
	_, err := h.service.CreatePurchaseRequest(r.Context(), CreatePRInput{
		CompanyID:  currentCompany(r),
		Number:     r.PostFormValue("number"),
		SupplierID: supplierID,
		RequestBy:  reqBy,
		Note:       r.PostFormValue("note"),
		Lines:      lines,
	})
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("create PR", slog.Any("error", err))
		h.render(w, r, "pages/procurement/pr_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/prs", "success", "PR berhasil dibuat")
}

// lineNumber is the number of line i of a form, 0 when the line has none.
func lineNumber(values []string, i int) (float64, error) {
	if i >= len(values) {
		return 0, nil
	}
	return shared.ParseOptionalAmount(values[i])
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
// normal validation error. A missing identity is forbidden; a loaded document
// owned by another company is deliberately indistinguishable from a missing
// document to the browser.
func writeCompanyScopeError(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, ErrCompanyScopeRequired) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return true
	}
	if errors.Is(err, ErrCompanyScopeMismatch) {
		http.NotFound(w, r)
		return true
	}
	return false
}

func (h *Handler) submitPR(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.SubmitPurchaseRequest(r.Context(), id, currentUser(r)); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("submit PR", slog.Any("error", err), slog.Int64("id", id))
		h.render(w, r, "pages/procurement/pr_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/prs", "success", "PR dikirim untuk approval")
}

func (h *Handler) createPO(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	prID, _ := strconv.ParseInt(r.PostFormValue("pr_id"), 10, 64)
	expectedWarehouseID, _ := strconv.ParseInt(r.PostFormValue("expected_warehouse_id"), 10, 64)
	expectedDate, _ := time.Parse("2006-01-02", r.PostFormValue("expected_date"))
	_, err := h.service.CreatePOFromPR(r.Context(), CreatePOInput{
		PRID:                prID,
		Number:              r.PostFormValue("number"),
		Currency:            r.PostFormValue("currency"),
		ExpectedDate:        expectedDate,
		ExpectedWarehouseID: expectedWarehouseID,
		Note:                r.PostFormValue("note"),
	})
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("create PO", slog.Any("error", err))
		h.render(w, r, "pages/procurement/po_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/pos", "success", "PO berhasil dibuat")
}

func (h *Handler) submitPO(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	actorID := currentUser(r)
	if err := h.service.SubmitPurchaseOrder(r.Context(), id, actorID); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("submit PO", slog.Any("error", err), slog.Int64("id", id))
		h.render(w, r, "pages/procurement/po_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/pos", "success", "PO diajukan")
}

func (h *Handler) approvePO(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.ApprovePurchaseOrder(r.Context(), id, currentUser(r)); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("approve PO", slog.Any("error", err), slog.Int64("id", id))
		h.render(w, r, "pages/procurement/po_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/pos", "success", "PO disetujui")
}

// emailPO enqueues a background job to send a PO via email.
func (h *Handler) emailPO(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid PO ID", http.StatusBadRequest)
		return
	}

	po, _, err := h.service.GetPOWithLines(r.Context(), id)
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("get PO for email", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/procurement/pos", "error", "Failed to retrieve PO")
		return
	}

	if h.documents == nil {
		h.redirectWithFlash(w, r, "/procurement/pos", "error", "Email delivery is not configured")
		return
	}
	email, err := h.documents.Send(r.Context(), jobs.DocumentPurchaseOrder, po.CompanyID, id, currentUser(r))
	if err != nil {
		h.logger.Warn("email PO", slog.Any("error", err), slog.Int64("id", id))
		h.redirectWithFlash(w, r, "/procurement/pos", "error", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/procurement/pos", "success", "PO "+po.Number+" akan dikirim ke "+email)
}

func (h *Handler) createGRN(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	poID, _ := strconv.ParseInt(r.PostFormValue("po_id"), 10, 64)
	warehouseID, _ := strconv.ParseInt(r.PostFormValue("warehouse_id"), 10, 64)
	supplierID, _ := strconv.ParseInt(r.PostFormValue("supplier_id"), 10, 64)
	receivedAt, _ := time.Parse("2006-01-02", r.PostFormValue("received_at"))
	productIDs := r.PostForm["product_id"]
	qtys := r.PostForm["qty"]
	costs := r.PostForm["unit_cost"]
	lots := r.PostForm["lot_number"]
	expiries := r.PostForm["expiry_date"]
	serials := r.PostForm["serial_numbers"]
	var lines []GRNLineInput
	for i := range productIDs {
		pid, _ := strconv.ParseInt(productIDs[i], 10, 64)
		qty, qtyErr := lineNumber(qtys, i)
		cost, costErr := lineNumber(costs, i)
		if err := errors.Join(qtyErr, costErr); err != nil || cost < 0 {
			h.render(w, r, "pages/procurement/grn_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(shared.ErrInvalidAmount)}}, http.StatusBadRequest)
			return
		}
		if pid == 0 || qty <= 0 {
			continue
		}
		line := GRNLineInput{ProductID: pid, Qty: qty, UnitCost: cost}
		if i < len(lots) {
			line.LotNumber = lots[i]
		}
		if i < len(expiries) && expiries[i] != "" {
			if value, err := time.Parse("2006-01-02", expiries[i]); err == nil {
				line.ExpiryDate = &value
			}
		}
		if i < len(serials) && serials[i] != "" {
			for _, serial := range strings.Split(serials[i], ",") {
				if value := strings.TrimSpace(serial); value != "" {
					line.SerialNumbers = append(line.SerialNumbers, value)
				}
			}
		}
		lines = append(lines, line)
	}
	_, err := h.service.CreateGoodsReceipt(r.Context(), CreateGRNInput{
		POID:        poID,
		WarehouseID: warehouseID,
		SupplierID:  supplierID,
		Number:      r.PostFormValue("number"),
		ReceivedAt:  receivedAt,
		Note:        r.PostFormValue("note"),
		Lines:       lines,
	})
	if err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("create GRN", slog.Any("error", err))
		h.render(w, r, "pages/procurement/grn_form.html", map[string]any{"Errors": formErrors{"general": shared.UserSafeMessage(err)}}, http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/grns", "success", "GRN dibuat")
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
		"CanPost": doc.GRN.Status == GRNStatusDraft && slices.Contains(granted, "procurement.edit"),
	}, status)
}

func (h *Handler) postGRN(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireCompany(w, r); !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := h.service.PostGoodsReceipt(r.Context(), id); err != nil {
		if writeCompanyScopeError(w, r, err) {
			return
		}
		h.logger.Error("post GRN", slog.Any("error", err), slog.Int64("id", id))
		h.grnPage(w, r, shared.UserSafeMessage(err), http.StatusBadRequest)
		return
	}
	h.redirectWithFlash(w, r, "/procurement/grns/"+strconv.FormatInt(id, 10), "success", "GRN diposting")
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
