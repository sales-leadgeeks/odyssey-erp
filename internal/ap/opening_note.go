package ap

import (
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/opening/notes"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// openingNote gives the page of an invoice from the opening balances what the form for a debit note needs.
func (h *Handler) openingNote(r *http.Request, invoice APInvoice, data map[string]any) {
	repo, ok := h.service.repo.(*pgRepository)
	if !ok || invoice.OpeningID == 0 {
		return
	}
	if granted, err := h.rbac.Granted(r); err != nil || !slices.Contains(granted, shared.PermFinanceAPDebitNoteCreate) {
		return
	}
	accounts, err := notes.Payable.Accounts(r.Context(), repo.pool, sessionCompany(r))
	if err != nil {
		h.logger.Error("accounts for a debit note", slog.Any("error", err))
		return
	}
	data["NoteAccounts"] = accounts
}

// createOpeningNote makes a draft of a debit note, which somebody posts on its page.
func (h *Handler) createOpeningNote(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	invoice, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	account, _ := strconv.ParseInt(r.PostFormValue("account_id"), 10, 64)
	repo, ok := h.service.repo.(*pgRepository)
	if !ok {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	id, err := notes.Payable.Draft(shared.OnceOnly(r, "opening debit note"), repo.pool, notes.Input{CompanyID: identity.CompanyID, InvoiceID: invoice, AccountID: account, ActorID: identity.UserID, Amount: r.PostFormValue("amount"), Reason: r.PostFormValue("reason")})
	if err != nil {
		h.logger.Warn("debit note on an opening invoice", slog.Any("error", err), slog.Int64("invoice", invoice))
		h.redirectWithFlash(w, r, "/finance/ap/invoices/"+strconv.FormatInt(invoice, 10), "error", shared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/finance/ap/debit-notes/"+strconv.FormatInt(id, 10), "success", "Draf nota debit dibuat / The draft of the debit note was made")
}
