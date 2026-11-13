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
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// reversalSuffix marks the source module of a reversal entry
// ("MANUAL:REVERSAL"); such entries can never be voided or reversed.
const reversalSuffix = ":REVERSAL"

// journalService is the part of *Service the handler uses.
type journalService interface {
	List(ctx context.Context) ([]JournalEntry, error)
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
	entries, err := h.service.List(r.Context())
	if err != nil {
		h.logger.Error("list journals", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	data := map[string]any{"JournalEntries": entries}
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
	accountIDs := r.PostForm["account_id"]
	debits := r.PostForm["debit"]
	credits := r.PostForm["credit"]
	departments := r.PostForm["department_id"]
	centers := r.PostForm["cost_center_id"]
	lines := make([]PostingLineInput, 0, len(accountIDs))
	for i, raw := range accountIDs {
		accountID, _ := strconv.ParseInt(raw, 10, 64)
		debit, _ := strconv.ParseFloat(valueAt(debits, i), 64)
		credit, _ := strconv.ParseFloat(valueAt(credits, i), 64)
		departmentID, _ := strconv.ParseInt(valueAt(departments, i), 10, 64)
		centerID, _ := strconv.ParseInt(valueAt(centers, i), 10, 64)
		var department, center *int64
		if departmentID > 0 {
			department = &departmentID
		}
		if centerID > 0 {
			center = &centerID
		}
		lines = append(lines, PostingLineInput{AccountID: accountID, Debit: debit, Credit: credit, DepartmentID: department, CostCenterID: center})
	}
	sess := shared.SessionFromContext(r.Context())
	actorID := int64(0)
	if sess != nil {
		actorID, _ = strconv.ParseInt(sess.User(), 10, 64)
	}
	_, err = h.service.PostJournal(r.Context(), PostingInput{PeriodID: periodID, Date: date, SourceModule: "MANUAL", SourceID: uuid.New(), Memo: r.PostFormValue("memo"), PostedBy: actorID, Lines: lines})
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	http.Redirect(w, r, "/accounting/journals", http.StatusSeeOther)
}

func (h *Handler) New(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		http.Error(w, "Database unavailable", 500)
		return
	}
	periods, _ := h.db.Query(r.Context(), `SELECT id,code,code FROM periods WHERE status='OPEN' ORDER BY start_date`)
	defer func() {
		if periods != nil {
			periods.Close()
		}
	}()
	accounts, _ := h.db.Query(r.Context(), `SELECT id,code,name FROM accounts WHERE is_active=true ORDER BY code`)
	defer func() {
		if accounts != nil {
			accounts.Close()
		}
	}()
	departments, _ := h.db.Query(r.Context(), `SELECT id,code,name FROM departments WHERE is_active=true ORDER BY code`)
	defer func() {
		if departments != nil {
			departments.Close()
		}
	}()
	centers, _ := h.db.Query(r.Context(), `SELECT id,code,name FROM cost_centers WHERE is_active=true ORDER BY code`)
	defer func() {
		if centers != nil {
			centers.Close()
		}
	}()
	data := map[string]any{"Periods": rowsToMaps(periods), "Accounts": rowsToMaps(accounts), "Departments": rowsToMaps(departments), "CostCenters": rowsToMaps(centers), "Today": time.Now().Format("2006-01-02")}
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
		"CanModify":   entry.Status == JournalStatusPosted && entry.SourceModule == manualSourceModule,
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
