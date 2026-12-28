package ar

import (
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/opening/notes"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// openingNote gives the page of an invoice from the opening balances what the form for a credit note needs.
func (h *Handler) openingNote(r *http.Request, companyID int64, invoice *ARInvoiceWithDetails, data map[string]any) {
	repo, ok := h.service.repo.(*Repository)
	if !ok || invoice.OpeningID == 0 {
		return
	}
	if granted, err := h.rbac.Granted(r); err != nil || !slices.Contains(granted, shared.PermFinanceARCreditNoteCreate) {
		return
	}
	accounts, err := notes.Receivable.Accounts(r.Context(), repo.pool, companyID)
	if err != nil {
		h.logger.Error("accounts for a credit note", slog.Any("error", err))
		return
	}
	data["NoteAccounts"] = accounts
}

// createOpeningNote makes a draft of a credit note, which somebody posts on its page.
func (h *Handler) createOpeningNote(w http.ResponseWriter, r *http.Request) {
	ident, ok := identity(r)
	if !ok {
		unauthorized(w)
		return
	}
	invoice, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	account, _ := strconv.ParseInt(r.PostFormValue("account_id"), 10, 64)
	repo, ok := h.service.repo.(*Repository)
	if !ok {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	id, err := notes.Receivable.Draft(shared.OnceOnly(r, "opening credit note"), repo.pool, notes.Input{CompanyID: ident.CompanyID, InvoiceID: invoice, AccountID: account, ActorID: ident.UserID, Amount: r.PostFormValue("amount"), Reason: r.PostFormValue("reason")})
	if err != nil {
		h.logger.Warn("credit note on an opening invoice", slog.Any("error", err), slog.Int64("invoice", invoice))
		h.redirectWithFlash(w, r, "/finance/ar/invoices/"+strconv.FormatInt(invoice, 10), "error", shared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, creditNoteURL(id), "success", "Draf nota kredit dibuat / The draft of the credit note was made")
}
