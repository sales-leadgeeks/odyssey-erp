package journals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// reversalSuffix marks the source module of a reversal entry
// ("MANUAL:REVERSAL"); such entries can never be voided or reversed.
const reversalSuffix = ":REVERSAL"

// journalService is the part of *Service the handler uses.
type journalService interface {
	List(ctx context.Context, companyID int64, filter ListFilter) ([]JournalEntry, error)
	Unassigned(ctx context.Context) (int64, error)
	PostJournal(ctx context.Context, input PostingInput) (JournalEntry, error)
	Get(ctx context.Context, companyID, id int64) (JournalEntry, error)
	VoidJournal(ctx context.Context, input VoidInput) (JournalEntry, error)
	ReverseJournal(ctx context.Context, input ReverseInput) (JournalEntry, error)
}

type Handler struct {
	service   journalService
	logger    *slog.Logger
	templates *view.Engine
	db        *pgxpool.Pool
	csrf      *shared.CSRFManager
}

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, db *pgxpool.Pool, csrf *shared.CSRFManager) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, db: db, csrf: csrf}
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, fromErr := shared.DayOr(q.Get("from"), time.Time{})
	to, toErr := shared.DayOr(q.Get("to"), time.Time{})
	if err := errors.Join(fromErr, toErr); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, shared.UserSafeMessage(shared.ErrInvalidDay))
		return
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = min(max(page, 1), 1_000_000)
	const size = 50
	filter := ListFilter{From: from, To: to, Text: strings.TrimSpace(q.Get("q")), Limit: size + 1, Offset: (page - 1) * size}
	entries, err := h.service.List(r.Context(), sessionCompanyID(r), filter)
	if err != nil {
		h.logger.Error("list journals", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	unassigned, err := h.service.Unassigned(r.Context())
	if err != nil {
		h.logger.Error("count journals without a company", slog.Any("error", err)) // the page works without
	}
	// The links to the other pages keep the filter.
	at := func(page int) string {
		q.Set("page", strconv.Itoa(page))
		return "/accounting/journals?" + q.Encode()
	}
	data := map[string]any{"JournalEntries": entries[:min(len(entries), size)], "Unassigned": unassigned, "From": q.Get("from"), "To": q.Get("to"), "Text": filter.Text, "Page": page}
	if page > 1 {
		data["Previous"] = at(page - 1)
	}
	if len(entries) > size {
		data["Next"] = at(page + 1)
	}
	viewData := view.TemplateData{Title: "Journal Entries", CSRFToken: shared.CSRFTokenFromContext(r.Context()), Data: data}
	if err := h.templates.Render(w, "pages/accounting/journals_list.html", viewData); err != nil {
		h.logger.Error("render journals", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", 400)
		return
	}
	periodID, _ := strconv.ParseInt(r.PostFormValue("period_id"), 10, 64)
	date, err := time.Parse("2006-01-02", r.PostFormValue("date"))
	if err != nil {
		http.Error(w, "Invalid date", 400)
		return
	}
	companyID := sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return
	}
	accountIDs := r.PostForm["account_id"]
	debits := r.PostForm["debit"]
	credits := r.PostForm["credit"]
	departments := r.PostForm["department_id"]
	centers := r.PostForm["cost_center_id"]
	lines := make([]PostingLineInput, 0, len(accountIDs))
	for i, raw := range accountIDs {
		accountID, _ := strconv.ParseInt(raw, 10, 64)
		debit, debitErr := formAmount(valueAt(debits, i))
		credit, creditErr := formAmount(valueAt(credits, i))
		if debitErr != nil || creditErr != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, fmt.Sprintf("Line %d: debit and credit must be plain numbers", i+1))
			return
		}
		departmentID, _ := strconv.ParseInt(valueAt(departments, i), 10, 64)
		centerID, _ := strconv.ParseInt(valueAt(centers, i), 10, 64)
		var department, center *int64
		if departmentID > 0 {
			department = &departmentID
		}
		if centerID > 0 {
			center = &centerID
		}
		lines = append(lines, PostingLineInput{AccountID: accountID, DebitDecimal: debit, CreditDecimal: credit, CompanyID: &companyID, DepartmentID: department, CostCenterID: center})
	}
	sess := shared.SessionFromContext(r.Context())
	actorID := int64(0)
	if sess != nil {
		actorID, _ = strconv.ParseInt(sess.User(), 10, 64)
	}
	if err := h.checkReferences(r.Context(), companyID, lines); err != nil {
		if !errors.Is(err, errForeignReference) {
			h.logger.Error("check journal references", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		shared.WriteHTTPError(w, http.StatusBadRequest, "An account, department or cost center is not available in this company")
		return
	}
	source := uuid.New()
	if key := shared.Once(shared.OnceOnly(r, "journal")); key != "" {
		source = uuid.NewSHA1(uuid.NameSpaceOID, []byte("journal:"+key)) // a source has one entry
	}
	_, err = h.service.PostJournal(r.Context(), PostingInput{CompanyID: companyID, PeriodID: periodID, Date: date, SourceModule: "MANUAL", SourceID: source, Memo: r.PostFormValue("memo"), PostedBy: actorID, Lines: lines})
	if errors.Is(err, accountingshared.ErrSourceAlreadyLinked) {
		err = shared.ErrSentTwice
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	http.Redirect(w, r, "/accounting/journals", http.StatusSeeOther)
}

var errForeignReference = errors.New("accounting: reference outside the company")

// formAmount reads a debit or credit cell; blank is zero.
func formAmount(raw string) (fx.Decimal, error) {
	if strings.TrimSpace(raw) == "" {
		return fx.Decimal{}, nil
	}
	text, err := shared.ParseAmountText(raw)
	if err != nil {
		return fx.Decimal{}, err
	}
	amount, err := fx.ParseDecimal(text)
	if err != nil {
		return fx.Decimal{}, err
	}
	if amount.Cmp(amount.Round(2)) != 0 {
		return fx.Decimal{}, shared.ErrInvalidAmount
	}
	return amount, nil
}

// The choices a company has on a manual journal. Accounts without a company are
// shared; departments and cost centers always have one. Every company posts
// into the same months of the ledger and closes them by itself.
const (
	journalPeriodsSQL     = `SELECT p.id,p.code,p.code FROM periods p WHERE p.id IN (ledger_period_of($1,p.start_date),ledger_period_of($1,p.end_date)) AND ledger_period_status(p.id,ARRAY[$1::bigint])='OPEN'`
	journalAccountsSQL    = `SELECT a.id,a.code,a.name FROM accounts a WHERE a.is_active AND (a.company_id=$1 OR a.company_id IS NULL)`
	journalDepartmentsSQL = `SELECT d.id,d.code,d.name FROM departments d WHERE d.is_active AND d.company_id=$1`
	journalCentersSQL     = `SELECT c.id,c.code,c.name FROM cost_centers c WHERE c.is_active AND c.company_id=$1`
)

// checkReferences refuses ids that the form would not have offered.
func (h *Handler) checkReferences(ctx context.Context, companyID int64, lines []PostingLineInput) error {
	if h.db == nil {
		return nil
	}
	var accounts, departments, centers []int64
	for _, line := range lines {
		accounts = append(accounts, line.AccountID)
		if line.DepartmentID != nil {
			departments = append(departments, *line.DepartmentID)
		}
		if line.CostCenterID != nil {
			centers = append(centers, *line.CostCenterID)
		}
	}
	for _, check := range []struct {
		choices string
		ids     []int64
	}{{journalAccountsSQL, accounts}, {journalDepartmentsSQL, departments}, {journalCentersSQL, centers}} {
		var foreign bool
		if err := h.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM unnest($2::bigint[]) given(id) WHERE given.id NOT IN (SELECT id FROM (`+check.choices+`) offered))`, companyID, check.ids).Scan(&foreign); err != nil {
			return err
		}
		if foreign {
			return errForeignReference
		}
	}
	return nil
}

func (h *Handler) New(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		http.Error(w, "Database unavailable", 500)
		return
	}
	companyID := sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return
	}
	data := map[string]any{"Today": time.Now().Format("2006-01-02")}
	for name, query := range map[string]string{
		"Periods": journalPeriodsSQL + ` ORDER BY p.start_date`, "Accounts": journalAccountsSQL + ` ORDER BY a.code`,
		"Departments": journalDepartmentsSQL + ` ORDER BY d.code`, "CostCenters": journalCentersSQL + ` ORDER BY c.code`,
	} {
		rows, err := h.db.Query(r.Context(), query, companyID)
		if err != nil {
			h.logger.Error("journal form choices", slog.String("list", name), slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		data[name] = rowsToMaps(rows)
		rows.Close()
	}
	token := ""
	if h.csrf != nil {
		token, _ = h.csrf.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
	}
	_ = h.templates.Render(w, "pages/accounting/journal_form.html", view.TemplateData{Title: "New journal entry", CSRFToken: token, Data: data})
}
func valueAt(values []string, i int) string {
	if i < len(values) {
		return values[i]
	}
	return ""
}
func rowsToMaps(rows interface {
	Next() bool
	Scan(...any) error
}) []map[string]any {
	result := []map[string]any{}
	for rows != nil && rows.Next() {
		var id int64
		var code, name string
		if rows.Scan(&id, &code, &name) == nil {
			result = append(result, map[string]any{"ID": id, "Code": code, "Name": name})
		}
	}
	return result
}

// Show renders one journal entry with its lines. Entries whose lines belong
// to another company are reported as not found.
func (h *Handler) Show(w http.ResponseWriter, r *http.Request) {
	id, ok := entryIDParam(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	companyID := sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return
	}
	entry, err := h.service.Get(r.Context(), companyID, id)
	if err != nil {
		h.writeActionError(w, "show journal", err)
		return
	}
	var totalDebit, totalCredit float64
	for _, line := range entry.Lines {
		totalDebit += line.Debit
		totalCredit += line.Credit
	}
	sess := shared.SessionFromContext(r.Context())
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	token := shared.CSRFTokenFromContext(r.Context())
	if h.csrf != nil {
		token, _ = h.csrf.EnsureToken(r.Context(), sess)
	}
	data := map[string]any{
		"Entry":       entry,
		"Status":      string(entry.Status),
		"TotalDebit":  totalDebit,
		"TotalCredit": totalCredit,
		"CanModify":   entry.Status == JournalStatusPosted && entry.SourceModule == manualSourceModule && !entry.Reversed,
		"Reversed":    entry.Reversed,
		"IsReversal":  strings.HasSuffix(entry.SourceModule, reversalSuffix),
	}
	viewData := view.TemplateData{Title: fmt.Sprintf("Journal entry #%d", entry.Number), CSRFToken: token, Flash: flash, Data: data}
	if err := h.templates.Render(w, "pages/accounting/journal_detail.html", viewData); err != nil {
		h.logger.Error("render journal detail", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

// Void marks a POSTED manual entry VOID. Company and actor come from the
// session only; the route is behind the ledger-mutation guard.
func (h *Handler) Void(w http.ResponseWriter, r *http.Request) {
	id, actorID, companyID, ok := h.actionContext(w, r)
	if !ok {
		return
	}
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	if reason == "" {
		http.Error(w, "reason is required", http.StatusBadRequest)
		return
	}
	_, err := h.service.VoidJournal(r.Context(), VoidInput{
		EntryID:   id,
		CompanyID: companyID,
		ActorID:   actorID,
		Reason:    reason,
	})
	if err != nil {
		h.writeActionError(w, "void journal", err)
		return
	}
	addFlash(r, "success", "Journal entry voided")
	http.Redirect(w, r, entryPath(id), http.StatusSeeOther)
}

// Reverse posts the debit/credit swap of a POSTED manual entry and redirects
// to the new reversal entry. Override is never set, so a LOCKED original
// period is always rejected.
func (h *Handler) Reverse(w http.ResponseWriter, r *http.Request) {
	id, actorID, companyID, ok := h.actionContext(w, r)
	if !ok {
		return
	}
	reversal, err := h.service.ReverseJournal(r.Context(), ReverseInput{
		EntryID:   id,
		CompanyID: companyID,
		ActorID:   actorID,
		Memo:      strings.TrimSpace(r.PostFormValue("memo")),
	})
	if err != nil {
		h.writeActionError(w, "reverse journal", err)
		return
	}
	addFlash(r, "success", "Reversal entry posted")
	http.Redirect(w, r, entryPath(reversal.ID), http.StatusSeeOther)
}

// actionContext resolves the entry id, the session actor (401 when absent)
// and the session company (403 when absent), and parses the form.
func (h *Handler) actionContext(w http.ResponseWriter, r *http.Request) (id, actorID, companyID int64, ok bool) {
	id, ok = entryIDParam(r)
	if !ok {
		http.NotFound(w, r)
		return 0, 0, 0, false
	}
	actorID = sessionActorID(r)
	if actorID <= 0 {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return 0, 0, 0, false
	}
	companyID = sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return 0, 0, 0, false
	}
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Invalid form")
		return 0, 0, 0, false
	}
	return id, actorID, companyID, true
}

// actionErrorStatus maps journal service errors to an HTTP status and a
// user-facing message. ok is false for unexpected errors.
func actionErrorStatus(err error) (status int, message string, ok bool) {
	switch {
	case errors.Is(err, accountingshared.ErrJournalNotFound):
		return http.StatusNotFound, "Journal entry not found", true
	case errors.Is(err, accountingshared.ErrForeignAccount):
		return http.StatusBadRequest, "An account of this journal does not belong to this company", true
	case errors.Is(err, accountingshared.ErrInvalidStatus):
		return http.StatusConflict, "Only posted journal entries can be voided or reversed", true
	case errors.Is(err, accountingshared.ErrAlreadyReversed):
		return http.StatusConflict, "This journal entry has already been reversed", true
	case errors.Is(err, accountingshared.ErrInvalidSource):
		return http.StatusConflict, "Only manual journal entries can be voided or reversed", true
	case errors.Is(err, accountingshared.ErrConcurrentUpdate):
		return http.StatusConflict, "The journal entry was changed by another request; reload and try again", true
	case errors.Is(err, accountingshared.ErrPeriodLocked):
		return http.StatusBadRequest, "The accounting period is locked", true
	case errors.Is(err, accountingshared.ErrInvalidPeriod):
		return http.StatusBadRequest, "No open accounting period is available for this operation", true
	case errors.Is(err, accountingshared.ErrDateOutOfRange):
		return http.StatusBadRequest, "The date is outside the accounting period", true
	}
	return 0, "", false
}

func (h *Handler) writeActionError(w http.ResponseWriter, op string, err error) {
	if status, msg, ok := actionErrorStatus(err); ok {
		shared.WriteHTTPError(w, status, msg)
		return
	}
	h.logger.Error(op, slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func entryIDParam(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func entryPath(id int64) string {
	return "/accounting/journals/" + strconv.FormatInt(id, 10)
}

func sessionActorID(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func sessionCompanyID(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	return id
}

func addFlash(r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
}
