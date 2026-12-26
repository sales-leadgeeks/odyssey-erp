package treasury

import (
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

const (
	accountsPath = "/finance/treasury/accounts"
	batchesPath  = "/finance/treasury/batches"
)

// Pages are where people keep the bank accounts of suppliers and take payment batches from the proposal to the bank and
// back. Programs use the same paths with JSON.
type Pages struct {
	*OperationsHandler
	service *Service
	payouts *Payouts // nil where payments go to the bank as a file only
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewPages returns the pages of a service.
func NewPages(shell *OperationsHandler, service *Service, pool *pgxpool.Pool) *Pages {
	return &Pages{OperationsHandler: shell, service: service, pool: pool, queries: sqlc.New(pool)}
}

// SetPayouts lets batches go through a provider.
func (p *Pages) SetPayouts(payouts *Payouts) { p.payouts = payouts }

// SetPages adds the pages.
func (h *Handler) SetPages(pages *Pages) { h.pages = pages }

// either answers a form with a page and everything else as an API.
func either(page, api http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "application/x-www-form-urlencoded" {
			page(w, r)
			return
		}
		api(w, r)
	}
}

func (p *Pages) mount(r chi.Router, require func(...string) func(http.Handler) http.Handler) {
	view := []string{shared.PermFinancePaymentView}
	duties := []string{shared.PermFinancePaymentPropose, shared.PermFinancePaymentApprove, shared.PermFinancePaymentExecute}
	r.With(require(view...)).Get("/accounts", p.accounts)
	r.With(require(shared.PermFinancePaymentPropose)).Post("/accounts", p.addAccount)
	r.With(require(shared.PermFinancePaymentApprove)).Post("/bank-accounts/{id}/reject", p.accountAction)
	r.With(require(duties...)).Post("/bank-accounts/{id}/hold", p.accountAction)
	r.With(require(shared.PermFinancePaymentApprove)).Post("/bank-accounts/{id}/release", p.accountAction)
	r.With(require(duties...)).Post("/bank-accounts/{id}/close", p.accountAction)

	r.With(require(view...)).Get("/batches", p.batches)
	r.With(require(shared.PermFinancePaymentPropose)).Get("/batches/new", p.newBatch)
	r.With(require(view...)).Get("/batches/{id}", p.batch)
	r.With(require(shared.PermFinancePaymentExport)).Get("/batches/{id}/file", p.file)
	r.With(require(shared.PermFinancePaymentPropose)).Post("/batches/{id}/items/{item_id}/remove", p.removeItem)
	r.With(require(shared.PermFinancePaymentPropose, shared.PermFinancePaymentApprove)).Post("/batches/{id}/send-back", p.batchAction)
	r.With(require(duties...)).Post("/batches/{id}/drop", p.batchAction)
	r.With(require(shared.PermFinancePaymentExecute, shared.PermFinancePaymentApprove)).Post("/batches/{id}/items/{item_id}/stop", p.decide)
	r.With(require(shared.PermFinancePaymentExecute)).Post("/batches/{id}/items/{item_id}/found", p.decide)
	r.With(require(shared.PermFinancePaymentApprove)).Post("/batches/{id}/items/{item_id}/absent", p.decide)
}

func (p *Pages) may(r *http.Request, permission string) bool {
	granted, err := p.rbac.Granted(r)
	if err != nil {
		p.logger.Error("payment permissions", "error", err)
	}
	return slices.Contains(granted, permission)
}

// duties is what the user may do, for the buttons of a page.
func (p *Pages) duties(r *http.Request) map[string]bool {
	return map[string]bool{"Propose": p.may(r, shared.PermFinancePaymentPropose), "Approve": p.may(r, shared.PermFinancePaymentApprove), "Export": p.may(r, shared.PermFinancePaymentExport), "Execute": p.may(r, shared.PermFinancePaymentExecute)}
}

func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	p.renderError(w, r, http.StatusInternalServerError, err)
}

// done goes back to a page with what was done, or why it was not.
func (p *Pages) done(w http.ResponseWriter, r *http.Request, path, said string, err error) {
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		p.logger.Warn("supplier payments", "path", r.URL.Path, "error", err)
		p.flashRedirect(w, r, path, "error", shared.UserMessage(err))
		return
	}
	p.flashRedirect(w, r, path, "success", said)
}

func (p *Pages) accounts(w http.ResponseWriter, r *http.Request) {
	p.accountsPage(w, r, r.URL.Query(), "")
}

func (p *Pages) accountsPage(w http.ResponseWriter, r *http.Request, typed map[string][]string, problem string) {
	identity, _ := shared.IdentityFromContext(r.Context())
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	rows, err := p.queries.TreasuryAccountsPage(r.Context(), sqlc.TreasuryAccountsPageParams{CompanyID: identity.CompanyID, Search: search})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	offers := choices.NewService(p.pool)
	suppliers, err := offers.Suppliers(r.Context(), identity.CompanyID)
	currency := ""
	if err == nil {
		currency, err = offers.BaseCurrency(r.Context(), identity.CompanyID)
	}
	if err != nil {
		p.failed(w, r, err)
		return
	}
	first := func(name, otherwise string) string {
		if values := typed[name]; len(values) > 0 && values[0] != "" {
			return values[0]
		}
		return otherwise
	}
	form := map[string]string{"Supplier": first("supplier_id", ""), "Holder": first("holder", ""), "Bank": first("bank_name", ""), "BankCode": first("routing_number", ""), "Number": first("account_number", ""), "Currency": first("currency", currency), "Evidence": first("evidence_ref", "")}
	if problem != "" {
		w.WriteHeader(http.StatusUnprocessableEntity)
	}
	p.render(w, r, "pages/finance/supplier_accounts.html", "Rekening pemasok / Bank accounts of suppliers", map[string]any{
		"Accounts": rows[:min(len(rows), 500)], "More": len(rows) > 500, "Search": search, "Suppliers": suppliers, "Form": form, "Problem": problem, "May": p.duties(r), "User": identity.UserID})
}

func (p *Pages) addAccount(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	supplier, _ := strconv.ParseInt(r.PostFormValue("supplier_id"), 10, 64)
	if supplier <= 0 {
		p.accountsPage(w, r, r.PostForm, "Pilih pemasok / Choose a supplier")
		return
	}
	_, err := p.service.AddBankAccount(r.Context(), identity.CompanyID, supplier, identity.UserID, r.PostFormValue("bank_name"), r.PostFormValue("account_number"), r.PostFormValue("routing_number"), r.PostFormValue("currency"), r.PostFormValue("evidence_ref"), r.PostFormValue("holder"))
	if err != nil {
		p.logger.Warn("record a bank account of a supplier", "error", err)
		p.accountsPage(w, r, r.PostForm, shared.UserMessage(err))
		return
	}
	p.done(w, r, accountsPath, "Rekening dicatat dan menunggu persetujuan orang lain / The account is recorded and waits for somebody else to approve it", nil)
}

// lastPart is the action in the path of a request.
func lastPart(r *http.Request) string { return r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] }

func (p *Pages) accountAction(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, ok := treasuryParamID(r, "id")
	if !ok {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	var err error
	said, why := "", r.PostFormValue("reason")
	switch lastPart(r) {
	case "approve":
		said = "Rekening disetujui / The account is approved"
		_, err = p.service.ApproveBankAccount(r.Context(), identity.CompanyID, id, identity.UserID)
	case "reject":
		said = "Rekening ditolak / The account is rejected"
		_, err = p.service.RejectBankAccount(r.Context(), identity.CompanyID, id, identity.UserID, why)
	case "hold":
		said = "Pembayaran ke rekening ini ditahan / Payments to this account are on hold"
		_, err = p.service.HoldBankAccount(r.Context(), identity.CompanyID, id, identity.UserID, true, why)
	case "release":
		said = "Pembayaran ke rekening ini boleh lagi / Payments to this account may go on"
		_, err = p.service.HoldBankAccount(r.Context(), identity.CompanyID, id, identity.UserID, false, why)
	case "close":
		said = "Rekening ditutup / The account is closed"
		_, err = p.service.CloseBankAccount(r.Context(), identity.CompanyID, id, identity.UserID, why)
	}
	p.done(w, r, accountsPath, said, err)
}

var batchStatuses = []string{"DRAFT", "PENDING_APPROVAL", "APPROVED", "PROCESSING", "EXPORTED", "SETTLED", "CANCELLED"}

func (p *Pages) batches(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	status := r.URL.Query().Get("status")
	if !slices.Contains(batchStatuses, status) {
		status = ""
	}
	rows, err := p.queries.TreasuryBatchesPage(r.Context(), sqlc.TreasuryBatchesPageParams{CompanyID: identity.CompanyID, Status: status})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, "pages/finance/payment_batches.html", "Batch pembayaran / Payment batches", map[string]any{
		"Batches": rows[:min(len(rows), 500)], "More": len(rows) > 500, "Status": status, "Statuses": batchStatuses, "May": p.duties(r)})
}

// toPay is an invoice on the form of a batch, with the accounts to which it can be paid.
type toPay struct {
	sqlc.TreasuryInvoicesToPayRow
	Accounts []sqlc.TreasuryPayableAccountsRow
	Late     bool
}

// newBatch lists what is due, to choose from: for a new batch, or for one that nobody has sent yet.
func (p *Pages) newBatch(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	query := r.URL.Query()
	offers := choices.NewService(p.pool)
	currency, err := offers.BaseCurrency(r.Context(), identity.CompanyID)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	if typed, err := normalizeCurrency(query.Get("currency")); err == nil {
		currency = typed
	}
	today := shared.BusinessToday()
	until, err := shared.DayOr(query.Get("until"), today.AddDate(0, 0, 7))
	if err != nil {
		until = today.AddDate(0, 0, 7)
	}
	var into *PaymentBatch
	if id, _ := strconv.ParseInt(query.Get("batch"), 10, 64); id > 0 {
		batch, err := p.service.repo.GetPaymentBatch(r.Context(), identity.CompanyID, id)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		into, currency = &batch, batch.Currency
	}
	invoices, err := p.queries.TreasuryInvoicesToPay(r.Context(), sqlc.TreasuryInvoicesToPayParams{CompanyID: identity.CompanyID, Currency: currency, Until: pgtype.Date{Time: until, Valid: true}})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	accounts, err := p.queries.TreasuryPayableAccounts(r.Context(), sqlc.TreasuryPayableAccountsParams{CompanyID: identity.CompanyID, Currency: currency})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	of := map[int64][]sqlc.TreasuryPayableAccountsRow{}
	for _, account := range accounts {
		of[account.SupplierID] = append(of[account.SupplierID], account)
	}
	lines := make([]toPay, 0, len(invoices))
	for _, invoice := range invoices[:min(len(invoices), 500)] {
		invoice.Open = Amount(invoice.Open).Short()
		lines = append(lines, toPay{TreasuryInvoicesToPayRow: invoice, Accounts: of[invoice.SupplierID], Late: invoice.DueAt.Time.Before(today)})
	}
	sources, err := p.queries.ActiveBankAccounts(r.Context(), sqlc.ActiveBankAccountsParams{CompanyID: identity.CompanyID, Currency: currency})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, "pages/finance/payment_batch_new.html", "Usulkan pembayaran / Propose payments", map[string]any{
		"Invoices": lines, "More": len(invoices) > 500, "Currency": currency, "Until": until.Format(time.DateOnly), "Sources": sources, "Batch": into})
}

// propose makes a batch of the invoices that somebody chose, or adds them to one. What cannot be paid is left out and named.
func (p *Pages) propose(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	chosen := map[int64]bool{}
	for _, text := range r.PostForm["invoice_id"] {
		if id, err := strconv.ParseInt(text, 10, 64); err == nil && id > 0 {
			chosen[id] = true
		}
	}
	again := batchesPath + "/new?currency=" + shared.CleanText(r.PostForm.Get("currency"), 3)
	if len(chosen) == 0 || len(chosen) > 500 {
		p.done(w, r, again, "", refuse("Pilih 1 sampai 500 tagihan / Choose 1 to 500 invoices"))
		return
	}
	batch, created, err := p.batchFor(r, identity)
	if err != nil {
		p.done(w, r, again, "", err)
		return
	}
	var problems [][2]string // in both languages
	added := 0
	for _, id := range slices.Sorted(maps.Keys(chosen)) {
		field := strconv.FormatInt(id, 10)
		account, _ := strconv.ParseInt(r.PostForm.Get("account_"+field), 10, 64)
		var supplier int64
		number := ""
		// Whose invoice it is, so that a wrong account is refused as one of another supplier.
		err := p.pool.QueryRow(r.Context(), `SELECT i.supplier_id,i.number FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND s.company_id=$2`, id, identity.CompanyID).Scan(&supplier, &number)
		if err == nil {
			_, err = p.service.AddBatchItem(r.Context(), identity.CompanyID, batch.ID, supplier, account, r.PostForm.Get("amount_"+field), id, identity.UserID)
		}
		if err != nil {
			p.logger.Warn("add a payment to a batch", "batch_id", batch.ID, "invoice_id", id, "error", err)
			problems = append(problems, bilingual(number+": ", shared.UserMessage(err)))
			continue
		}
		added++
	}
	path := fmt.Sprintf("%s/%d", batchesPath, batch.ID)
	switch {
	case added == 0 && created:
		if _, err := p.service.CancelBatch(r.Context(), identity.CompanyID, batch.ID, identity.UserID, "Tidak ada pembayaran / No payments", false); err != nil {
			p.logger.Error("drop an empty payment batch", "batch_id", batch.ID, "error", err)
		}
		p.done(w, r, again, "", refuse(problems[0][0]+" / "+problems[0][1]))
	case len(problems) > 0:
		p.flashRedirect(w, r, path, "warning", fmt.Sprintf("%d pembayaran ditambahkan, %d tidak. %s / %d payments added, %d not. %s", added, len(problems), problems[0][0], added, len(problems), problems[0][1]))
	default:
		p.done(w, r, path, fmt.Sprintf("%d pembayaran ditambahkan / %d payments added", added, added), nil)
	}
}

// bilingual puts a text before both languages of a message.
func bilingual(before, message string) [2]string {
	indonesian, english, both := strings.Cut(message, " / ")
	if !both {
		english = indonesian
	}
	return [2]string{before + indonesian, before + english}
}

// batchFor is the batch that the form names, or a new one.
func (p *Pages) batchFor(r *http.Request, identity shared.RequestIdentity) (PaymentBatch, bool, error) {
	if id, _ := strconv.ParseInt(r.PostFormValue("batch_id"), 10, 64); id > 0 {
		batch, err := p.service.repo.GetPaymentBatch(r.Context(), identity.CompanyID, id)
		return batch, false, err
	}
	currency, err := normalizeCurrency(r.PostForm.Get("currency"))
	if err != nil {
		return PaymentBatch{}, false, refuse("Mata uang ditulis dengan tiga huruf, misalnya IDR / Write the currency in three letters, for example IDR")
	}
	source, _ := strconv.ParseInt(r.PostFormValue("source_bank_account_id"), 10, 64)
	if source <= 0 {
		return PaymentBatch{}, false, refuse("Pilih rekening asal / Choose the account to pay from")
	}
	owned, err := p.service.repo.(BatchConfigurationValidator).SourceBankAccountBelongsToCompany(r.Context(), source, identity.CompanyID, currency)
	if err != nil {
		return PaymentBatch{}, false, err
	}
	if !owned {
		return PaymentBatch{}, false, refuse("Rekening asal harus aktif, dalam mata uang yang sama, dan punya akun buku besar / The account to pay from has to be active, in the same currency, and have a ledger account")
	}
	reference, err := shared.NextDocumentNumber(r.Context(), p.pool, shared.PaymentBatchNumbers, identity.CompanyID, shared.BusinessToday())
	if err != nil {
		return PaymentBatch{}, false, err
	}
	batch, err := p.service.repo.CreatePaymentBatch(r.Context(), PaymentBatchCreate{CompanyID: identity.CompanyID, ReferenceCode: reference, Currency: currency, ProposedBy: identity.UserID, SourceBankAccountID: &source})
	return batch, true, err
}

func (p *Pages) batch(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := treasuryParamID(r, "id")
	batch, err := p.service.repo.GetPaymentBatch(r.Context(), identity.CompanyID, id)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	items, err := p.queries.TreasuryBatchPayments(r.Context(), sqlc.TreasuryBatchPaymentsParams{CompanyID: identity.CompanyID, BatchID: id})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	var connections []Connection
	if p.payouts != nil && batch.Status == "APPROVED" {
		if connections, err = p.payouts.Connections(r.Context(), identity.CompanyID); err != nil {
			p.failed(w, r, err)
			return
		}
	}
	through, unsent := false, false // a provider, and what can be sent to it again
	for _, item := range items {
		through = through || item.State != ""
		unsent = unsent || batch.Status == "PROCESSING" && item.Status == "ACTIVE" && (item.State == "" || item.State == "APPROVED" && strings.HasPrefix(item.Command, "DEAD_LETTERED"))
	}
	people, err := p.queries.TreasuryBatchPeople(r.Context(), sqlc.TreasuryBatchPeopleParams{ID: id, CompanyID: identity.CompanyID})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	p.render(w, r, "pages/finance/payment_batch.html", batch.ReferenceCode, map[string]any{
		"Batch": batch, "Items": items, "People": people, "May": p.duties(r), "Mine": batch.ProposedBy == identity.UserID, "Editable": editable(batch.Status), "Today": shared.BusinessToday().Format(time.DateOnly), "Connections": connections, "Through": through, "Unsent": unsent, "User": identity.UserID})
}

// decide says what is to become of a payment that goes through a provider.
func (p *Pages) decide(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := treasuryParamID(r, "id")
	item, _ := treasuryParamID(r, "item_id")
	if p.payouts == nil {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	what := lastPart(r)
	said := map[string]string{
		StopPayment:   "Pembayaran dihentikan; tagihannya dapat dibayar lagi / The payment is stopped; its invoice can be paid again",
		FoundPayment:  "Nomornya dicatat; hasilnya dibukukan begitu penyedia membayar / The number is recorded; the result is booked as soon as the provider has paid",
		AbsentPayment: "Dicatat; sisa tagihannya dapat dibayar lagi / Recorded; what is left of the invoice can be paid again",
	}[what]
	p.done(w, r, fmt.Sprintf("%s/%d", batchesPath, id), said, p.payouts.Decide(r.Context(), identity.CompanyID, id, item, identity.UserID, what, r.PostFormValue("number")))
}

func (p *Pages) removeItem(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := treasuryParamID(r, "id")
	item, _ := treasuryParamID(r, "item_id")
	p.done(w, r, fmt.Sprintf("%s/%d", batchesPath, id), "Pembayaran dikeluarkan dari batch / The payment is out of the batch", p.service.RemoveBatchItem(r.Context(), identity.CompanyID, id, item, identity.UserID))
}

func (p *Pages) batchAction(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := treasuryParamID(r, "id")
	var err error
	said, why := "", r.PostFormValue("reason")
	switch lastPart(r) {
	case "submit":
		said = "Batch menunggu persetujuan / The batch waits for approval"
		_, err = p.service.SubmitBatch(r.Context(), identity.CompanyID, id, identity.UserID)
	case "approve":
		said = "Batch disetujui / The batch is approved"
		_, err = p.service.ApproveBatch(r.Context(), identity.CompanyID, id, identity.UserID)
	case "send-back":
		said = "Batch dikembalikan / The batch is sent back"
		_, err = p.service.SendBack(r.Context(), identity.CompanyID, id, identity.UserID, why)
	case "export":
		said = "Berkas untuk bank siap diunduh / The file for the bank is ready"
		_, err = p.service.ExportBatch(r.Context(), identity.CompanyID, id, identity.UserID, &CSVEncoder{})
	case "execute":
		if p.payouts == nil {
			err = refuse("Perusahaan ini tidak mengirim batch lewat penyedia pembayaran / This company does not send batches through a payment provider")
			break
		}
		connection, _ := strconv.ParseInt(r.PostFormValue("connection_id"), 10, 64)
		said = "Pembayaran sedang dikirim; hasilnya muncul di sini / The payments are being sent; the results appear here"
		_, err = p.payouts.Send(r.Context(), identity.CompanyID, id, connection, identity.UserID)
	case "settle":
		said = "Pembayaran dicatat di utang / The payments are recorded in payables"
		var paidAt time.Time
		if paidAt, err = shared.DayOr(r.PostFormValue("paid_at"), shared.BusinessToday()); err == nil {
			_, err = p.service.SettleBatch(r.Context(), identity.CompanyID, id, identity.UserID, paidAt)
		}
	case "cancel", "drop": // a batch at the bank is for those who may send one
		said = "Batch dibatalkan; tagihannya dapat dibayar lagi / The batch is cancelled; its invoices can be paid again"
		_, err = p.service.CancelBatch(r.Context(), identity.CompanyID, id, identity.UserID, why, lastPart(r) == "cancel")
	}
	p.done(w, r, fmt.Sprintf("%s/%d", batchesPath, id), said, err)
}

// file gives the file of an exported batch as it went to the bank.
func (p *Pages) file(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := treasuryParamID(r, "id")
	row, err := p.queries.TreasuryBatchFile(r.Context(), sqlc.TreasuryBatchFileParams{ID: id, CompanyID: identity.CompanyID})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": row.ReferenceCode + ".csv"}))
	_, _ = w.Write(row.ExportedFile)
}
