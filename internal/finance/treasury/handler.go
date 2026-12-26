package treasury

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type Handler struct {
	service    *Service
	operations *OperationsHandler
	pages      *Pages
}

func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// SetOperationsHandler attaches the SSR operations workbench after the
// shared application dependencies (templates, RBAC, and finance outbox) are
// initialized. Keeping this setter preserves the existing treasury JSON
// handler constructor and its callers.
func (h *Handler) SetOperationsHandler(operations *OperationsHandler) {
	if h != nil {
		h.operations = operations
	}
}

func (h *Handler) MountRoutes(r chi.Router) {
	if h.operations != nil {
		r.Route("/operations", h.operations.MountRoutes)
	}
	r.Post("/suppliers/{supplier_id}/bank-accounts", h.AddBankAccount)
	r.Post("/bank-accounts/{id}/approve", h.ApproveBankAccount)
	r.Get("/suppliers/{supplier_id}/bank-accounts", h.ListBankAccounts)

	r.Post("/batches", h.CreateBatch)
	r.Post("/batches/{id}/items", h.AddBatchItem)
	r.Delete("/batches/{id}/items/{item_id}", h.RemoveBatchItem)
	r.Post("/batches/{id}/submit", h.SubmitBatch)
	r.Post("/batches/{id}/approve", h.ApproveBatch)
	r.Post("/batches/{id}/export", h.ExportBatch)
	r.Post("/batches/{id}/execute", h.ExecuteBatch)
	r.Post("/batches/{id}/settle", h.SettleBatch)
	r.Post("/batches/{id}/cancel", h.CancelBatch)
}

// MountScopedRoutes mounts the treasury API with a separate permission for
// each payment duty. The normal MountRoutes method remains available for
// local/development callers that intentionally do not install route RBAC.
// require is supplied by the application router so the scoped middleware can
// evaluate the active company/branch rather than falling back to global roles.
func (h *Handler) MountScopedRoutes(r chi.Router, require func(...string) func(http.Handler) http.Handler) {
	if require == nil {
		h.MountRoutes(r)
		return
	}
	if h.operations != nil {
		r.Route("/operations", h.operations.MountRoutes)
	}
	h.operations.mountRules(r, require)
	pages := h.pages
	if pages != nil {
		pages.mount(r, require)
	}
	r.With(require(shared.PermFinancePaymentView)).Get("/suppliers/{supplier_id}/bank-accounts", h.ListBankAccounts)
	r.With(require(shared.PermFinancePaymentPropose)).Post("/suppliers/{supplier_id}/bank-accounts", h.AddBankAccount)
	r.With(require(shared.PermFinancePaymentApprove)).Post("/bank-accounts/{id}/approve", either(pages.accountAction, h.ApproveBankAccount))

	r.With(require(shared.PermFinancePaymentPropose)).Post("/batches", either(pages.propose, h.CreateBatch))
	r.With(require(shared.PermFinancePaymentPropose)).Post("/batches/{id}/items", h.AddBatchItem)
	r.With(require(shared.PermFinancePaymentPropose)).Delete("/batches/{id}/items/{item_id}", h.RemoveBatchItem)
	r.With(require(shared.PermFinancePaymentPropose)).Post("/batches/{id}/submit", either(pages.batchAction, h.SubmitBatch))
	r.With(require(shared.PermFinancePaymentApprove)).Post("/batches/{id}/approve", either(pages.batchAction, h.ApproveBatch))
	r.With(require(shared.PermFinancePaymentExport)).Post("/batches/{id}/export", either(pages.batchAction, h.ExportBatch))
	r.With(require(shared.PermFinancePaymentExecute)).Post("/batches/{id}/execute", either(pages.batchAction, h.ExecuteBatch))
	r.With(require(shared.PermFinancePaymentExecute)).Post("/batches/{id}/settle", either(pages.batchAction, h.SettleBatch))
	r.With(require(shared.PermFinancePaymentExecute)).Post("/batches/{id}/cancel", either(pages.batchAction, h.CancelBatch))
}

func (h *Handler) AddBankAccount(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	supplierID, ok := treasuryParamID(r, "supplier_id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	var payload struct {
		BankName      string `json:"bank_name"`
		AccountNumber string `json:"account_number"`
		RoutingNumber string `json:"routing_number"`
		Currency      string `json:"currency"`
		EvidenceRef   string `json:"evidence_ref"`
		Holder        string `json:"holder"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	account, err := h.service.AddBankAccount(r.Context(), identity.CompanyID, supplierID, identity.UserID, payload.BankName, payload.AccountNumber, payload.RoutingNumber, payload.Currency, payload.EvidenceRef, payload.Holder)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusCreated, account)
}

func (h *Handler) ApproveBankAccount(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	accountID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	account, err := h.service.ApproveBankAccount(r.Context(), identity.CompanyID, accountID, identity.UserID)
	if err != nil {
		writeTreasuryError(w, http.StatusForbidden, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, account)
}

func (h *Handler) ListBankAccounts(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	supplierID, ok := treasuryParamID(r, "supplier_id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	accounts, err := h.service.ListBankAccounts(r.Context(), identity.CompanyID, supplierID)
	if err != nil {
		writeTreasuryError(w, http.StatusInternalServerError, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, accounts)
}

func (h *Handler) CreateBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}

	var payload struct {
		ReferenceCode       string `json:"reference_code"`
		Currency            string `json:"currency"`
		PaymentConnectionID int64  `json:"payment_connection_id"`
		SourceBankAccountID int64  `json:"source_bank_account_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	var batch PaymentBatch
	var err error
	if payload.PaymentConnectionID > 0 || payload.SourceBankAccountID > 0 {
		batch, err = h.service.CreatePaymentBatchConfigured(r.Context(), identity.CompanyID, payload.ReferenceCode, payload.Currency, payload.PaymentConnectionID, payload.SourceBankAccountID, identity.UserID)
	} else {
		batch, err = h.service.CreatePaymentBatch(r.Context(), identity.CompanyID, payload.ReferenceCode, payload.Currency, identity.UserID)
	}
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusCreated, batch)
}

func (h *Handler) AddBatchItem(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	var payload struct {
		SupplierID    int64  `json:"supplier_id"`
		BankAccountID int64  `json:"bank_account_id"`
		Amount        string `json:"amount"`
		APInvoiceID   int64  `json:"ap_invoice_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	if _, err := shared.ParseMoneyText(payload.Amount); errors.Is(err, shared.ErrUnclearAmount) {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	item, err := h.service.AddBatchItem(r.Context(), identity.CompanyID, batchID, payload.SupplierID, payload.BankAccountID, payload.Amount, payload.APInvoiceID, identity.UserID)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusCreated, item)
}

func (h *Handler) RemoveBatchItem(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, batchOK := treasuryParamID(r, "id")
	itemID, itemOK := treasuryParamID(r, "item_id")
	if !batchOK || !itemOK {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	if err := h.service.RemoveBatchItem(r.Context(), identity.CompanyID, batchID, itemID, identity.UserID); err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) SubmitBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	batch, err := h.service.SubmitBatch(r.Context(), identity.CompanyID, batchID, identity.UserID)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, batch)
}

func (h *Handler) ApproveBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	batch, err := h.service.ApproveBatch(r.Context(), identity.CompanyID, batchID, identity.UserID)
	if err != nil {
		writeTreasuryError(w, http.StatusForbidden, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, batch)
}

func (h *Handler) ExportBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	payload, err := h.service.ExportBatch(r.Context(), identity.CompanyID, batchID, identity.UserID, &CSVEncoder{})
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="batch_export.csv"`)
	_, _ = w.Write(payload)
}

func (h *Handler) SettleBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}

	var payload struct {
		PaidAt string `json:"paid_at"` // today if it is missing
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	paidAt, err := shared.DayOr(payload.PaidAt, time.Now())
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	batch, err := h.service.SettleBatch(r.Context(), identity.CompanyID, batchID, identity.UserID, paidAt)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, batch)
}

// CancelBatch ends an exported batch that the bank did not pay. The body says why.
func (h *Handler) CancelBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	batch, err := h.service.CancelBatch(r.Context(), identity.CompanyID, batchID, identity.UserID, payload.Reason, true)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusOK, batch)
}

func (h *Handler) ExecuteBatch(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		writeTreasuryError(w, http.StatusUnauthorized, shared.ErrUnauthorized)
		return
	}
	batchID, ok := treasuryParamID(r, "id")
	if !ok {
		writeTreasuryError(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	result, err := h.service.ExecuteBatch(r.Context(), identity.CompanyID, batchID, identity.UserID)
	if err != nil {
		writeTreasuryError(w, http.StatusBadRequest, err)
		return
	}
	writeTreasuryJSON(w, http.StatusAccepted, result)
}

func treasuryParamID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id, err == nil && id > 0
}

func writeTreasuryJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeTreasuryError(w http.ResponseWriter, status int, err error) {
	shared.WriteErrorStatus(w, status, err)
}
