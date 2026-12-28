package banking

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the pages of bank accounts.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	advances  func(r *http.Request) (customers, suppliers bool)
}

// NewHandler builds the handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf}
}

const accountsPath = "/finance/banking/accounts"

// OfferAdvances lets waiting rows of statements become advances. sides says of whom the viewer may record them.
func (h *Handler) OfferAdvances(sides func(r *http.Request) (customers, suppliers bool)) {
	h.advances = sides
}

func accountPath(id int64) string { return accountsPath + "/" + strconv.FormatInt(id, 10) }

// MountRoutes registers the routes below /finance/banking.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/accounts", h.list)
	r.Post("/accounts", h.createAccount)
	r.Get("/accounts/{id}", h.show)
	r.Post("/accounts/{id}/transactions", h.recordEntry)
	r.Post("/accounts/{id}/import", h.importStatement)
	r.Post("/transactions/{id}/reconcile", h.reconcile)
	r.Post("/transactions/{id}/unreconcile", h.unreconcile)
	r.Post("/pending", h.book)
	r.Post("/imports/{id}/undo", h.undoImport)
	r.Post("/transfer", h.transfer)
	r.Get("/till", h.till)
	r.Post("/till", h.settle)
	r.Post("/till/{id}/undo", h.unsettle)
}

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

func formID(r *http.Request, field string) int64 {
	id, _ := strconv.ParseInt(r.FormValue(field), 10, 64)
	return id
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "banking", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page with what happened.
func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, path, success string, err error) {
	message := shared.FlashMessage{Kind: "success", Message: success}
	if err != nil {
		h.logger.WarnContext(r.Context(), "banking: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserSafeMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, status int, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	data["Request"] = uuid.NewString() // so that a form counts once
	if err := h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	company := actorOf(r).CompanyID
	accounts, err := h.service.Accounts(r.Context(), company, 0)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ledger, err := h.service.LedgerAccounts(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/finance/banking/list.html", "Rekening bank / Bank accounts", http.StatusOK, map[string]any{"Accounts": accounts, "Ledger": ledger})
}

func (h *Handler) createAccount(w http.ResponseWriter, r *http.Request) {
	id, err := h.service.CreateAccount(r.Context(), actorOf(r), NewAccount{Name: r.FormValue("name"), AccountNumber: r.FormValue("account_number"), Currency: r.FormValue("currency"), InitialBalance: r.FormValue("initial_balance"), GLAccountID: formID(r, "gl_account_id")})
	path := accountsPath
	if err == nil {
		path = accountPath(id)
	}
	h.outcome(w, r, path, "Rekening ditambahkan / Bank account added", err)
}

func (h *Handler) show(w http.ResponseWriter, r *http.Request) {
	company := actorOf(r).CompanyID
	found, err := h.service.Accounts(r.Context(), company, pathID(r))
	if err == nil && len(found) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 100000)
	transactions, more, err := h.service.Transactions(r.Context(), found[0].Account, page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ledger, err := h.service.LedgerAccounts(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	imports, err := h.service.Imports(r.Context(), company, found[0].Account.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Imports": imports, "Account": found[0].Account, "Summary": found[0], "Transactions": transactions, "Ledger": ledger}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	if h.advances != nil {
		data["CustomerAdvances"], data["SupplierAdvances"] = h.advances(r)
	}
	h.render(w, r, "pages/finance/banking/detail.html", found[0].Account.Name, http.StatusOK, data)
}

// entryOf reads the fields that entries and transfers share.
func entryOf(r *http.Request) Entry {
	request, _ := uuid.Parse(r.FormValue("request"))
	date, _ := time.Parse(time.DateOnly, r.FormValue("date")) // a zero date is refused
	return Entry{Request: request, Date: date, Amount: r.FormValue("amount"), Received: r.FormValue("received"), Description: r.FormValue("description"), Reference: r.FormValue("reference"),
		Contra: formID(r, "contra_account_id"), From: formID(r, "from_account_id"), To: formID(r, "to_account_id")}
}

func (h *Handler) recordEntry(w http.ResponseWriter, r *http.Request) {
	err := h.service.Record(r.Context(), actorOf(r), pathID(r), entryOf(r))
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountPath(pathID(r)), "Transaksi dicatat dan dijurnal / Transaction recorded and posted", err)
}

func (h *Handler) transfer(w http.ResponseWriter, r *http.Request) {
	err := h.service.Transfer(r.Context(), actorOf(r), entryOf(r))
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountsPath, "Transfer dicatat / Transfer recorded", err)
}

// book posts the rows that were ticked.
func (h *Handler) book(w http.ResponseWriter, r *http.Request) {
	account := formID(r, "bank_account_id")
	var ids []uuid.UUID
	for _, text := range r.PostForm["row"] {
		id, err := uuid.Parse(text)
		if err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		ids = append(ids, id)
	}
	err := h.service.Book(r.Context(), actorOf(r), account, ids, formID(r, "contra_account_id"))
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountPath(account), "Transaksi dijurnal / Transactions posted", err)
}

func (h *Handler) undoImport(w http.ResponseWriter, r *http.Request) {
	account, err := h.service.UndoImport(r.Context(), actorOf(r), pathID(r))
	if account == 0 {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountPath(account), "Impor dibatalkan / Import undone", err)
}

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	sameAs := uuid.Nil
	if text := r.FormValue("same_as"); text != "" {
		if sameAs, err = uuid.Parse(text); err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
	}
	account, err := h.service.Reconcile(r.Context(), actorOf(r), id, sameAs)
	if account == 0 {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountPath(account), "Transaksi dicocokkan / Transaction reconciled", err)
}

func (h *Handler) unreconcile(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	account, err := h.service.Unreconcile(r.Context(), actorOf(r), id)
	if account == 0 {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, accountPath(account), "Pencocokan dibatalkan / The reconciliation was taken back", err)
}

const largestStatement = 5 << 20

// planned is a row of a statement before it is imported.
type planned struct {
	NormalizedStatementEntry
	Known bool
}

// importStatement shows what a file would add, and adds it when the user sends it back
// from there.
func (h *Handler) importStatement(w http.ResponseWriter, r *http.Request) {
	actor := actorOf(r)
	account, err := h.service.Account(r.Context(), actor.CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	refuse := func(problems ...string) {
		h.render(w, r, "pages/finance/banking/import.html", account.Name, http.StatusUnprocessableEntity, map[string]any{"Account": account, "Problems": problems})
	}
	name, content, confirmed := r.FormValue("filename"), []byte(nil), r.FormValue("content") != ""
	if confirmed {
		if content, err = base64.StdEncoding.DecodeString(r.FormValue("content")); err != nil {
			refuse("Pilih berkasnya lagi / Choose the file again")
			return
		}
	} else {
		file, header, err := r.FormFile("statement")
		if err != nil {
			refuse("Pilih berkas CSV atau OFX / Choose a CSV or OFX file")
			return
		}
		defer func() { _ = file.Close() }()
		name = header.Filename
		if content, err = io.ReadAll(io.LimitReader(file, largestStatement+1)); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	if len(content) > largestStatement {
		refuse("Berkas paling besar 5 MB / A file is at most 5 MB")
		return
	}
	entries, err := ParseStatement(name, content, account.Currency)
	var wrong *StatementError
	if errors.As(err, &wrong) {
		refuse(wrong.Problems...)
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if confirmed {
		hash := sha256.Sum256(content)
		result, err := h.service.importAs(r.Context(), &actor.UserID, account, entries, name, hex.EncodeToString(hash[:]))
		h.outcome(w, r, accountPath(account.ID), "Mutasi diimpor: "+strconv.Itoa(result.Imported)+" baru, "+strconv.Itoa(result.Skipped)+" sudah ada / Statement imported: "+strconv.Itoa(result.Imported)+" new, "+strconv.Itoa(result.Skipped)+" known", err)
		return
	}
	known, err := h.service.Known(r.Context(), account, entries)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	rows, fresh := make([]planned, len(entries)), 0
	in, out, nothingOut := fx.Decimal{}, fx.Decimal{}, true
	for i, entry := range entries {
		rows[i] = planned{entry, known[i]}
		amount, err := fx.ParseDecimal(entry.Amount.Amount.Amount)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		nothingOut = nothingOut && amount.Cmp(fx.Decimal{}) >= 0
		if known[i] {
			continue
		}
		fresh++
		if amount.Cmp(fx.Decimal{}) < 0 {
			out = out.Add(amount)
		} else {
			in = in.Add(amount)
		}
	}
	const shown = 500
	h.render(w, r, "pages/finance/banking/import.html", account.Name, http.StatusOK, map[string]any{"Account": account, "Filename": name, "Content": base64.StdEncoding.EncodeToString(content),
		"Rows": rows[:min(len(rows), shown)], "Hidden": max(len(rows)-shown, 0), "New": fresh, "Known": len(rows) - fresh, "In": in.String(), "Out": out.String(), "NothingOut": nothingOut})
}
