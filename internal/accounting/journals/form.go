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

	"github.com/google/uuid"

	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// formLine is a line of the page as somebody typed it.
type formLine struct {
	Account, Department, Center int64
	Debit, Credit               string
}

func (l formLine) empty() bool { return l.Debit == "" && l.Credit == "" }

// journalForm is an entry that is not posted yet.
type journalForm struct {
	Date, Memo string
	Lines      []formLine
	// Of the repetition whose month it is, if it is one.
	Repeat   int64
	Month    string
	Name     string
	Remember bool
}

func readForm(r *http.Request) journalForm {
	form := journalForm{Date: r.PostFormValue("date"), Memo: r.PostFormValue("memo"), Repeat: shared.FormID(r.PostFormValue("repeat")), Month: r.PostFormValue("month"), Remember: r.PostFormValue("remember") != ""}
	cell := func(name string, i int) string { return strings.TrimSpace(valueAt(r.PostForm[name], i)) }
	for i := range r.PostForm["account_id"] {
		form.Lines = append(form.Lines, formLine{Account: shared.FormID(cell("account_id", i)), Department: shared.FormID(cell("department_id", i)), Center: shared.FormID(cell("cost_center_id", i)), Debit: cell("debit", i), Credit: cell("credit", i)})
	}
	return form
}

// lines returns those that say something.
func (f journalForm) lines(companyID int64) ([]PostingLineInput, error) {
	var out []PostingLineInput
	some := func(id int64) *int64 {
		if id <= 0 {
			return nil
		}
		return &id
	}
	for i, line := range f.Lines {
		if line.empty() {
			continue
		}
		debit, debitErr := formAmount(line.Debit)
		credit, creditErr := formAmount(line.Credit)
		if debitErr != nil || creditErr != nil {
			return nil, refuse(fmt.Sprintf("Baris %[1]d: tulis debit dan kredit sebagai angka biasa / Line %[1]d: debit and credit must be plain numbers", i+1))
		}
		if zero := (fx.Decimal{}); debit.Cmp(zero) < 0 || credit.Cmp(zero) < 0 || debit.IsZero() == credit.IsZero() {
			return nil, refuse(fmt.Sprintf("Baris %[1]d: isi debit atau kredit dengan jumlah di atas nol / Line %[1]d: enter an amount above zero as debit or as credit", i+1))
		}
		if most := fx.MustDecimal("999999999999.99"); debit.Cmp(most) > 0 || credit.Cmp(most) > 0 {
			return nil, refuse(fmt.Sprintf("Baris %[1]d: jumlahnya terlalu besar / Line %[1]d: the amount is too large", i+1))
		}
		if line.Account <= 0 {
			return nil, refuse(fmt.Sprintf("Baris %[1]d: pilih akunnya / Line %[1]d: choose an account", i+1))
		}
		out = append(out, PostingLineInput{AccountID: line.Account, DebitDecimal: debit, CreditDecimal: credit, CompanyID: &companyID, DepartmentID: some(line.Department), CostCenterID: some(line.Center)})
	}
	return out, nil
}

// New shows an empty entry, or that of a month of a repetition.
func (h *Handler) New(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		http.Error(w, "Database unavailable", http.StatusInternalServerError)
		return
	}
	companyID := sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return
	}
	form := journalForm{Date: shared.BusinessToday().Format(time.DateOnly)}
	if id := shared.FormID(r.URL.Query().Get("repeat")); id > 0 && h.repeats != nil {
		month, err := time.Parse("2006-01", r.URL.Query().Get("month"))
		if err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		filled, err := h.repeats.Open(r.Context(), companyID, id, month)
		if err != nil {
			h.repeatFailed(w, r, err)
			return
		}
		form = journalForm{Date: filled.Day.Format(time.DateOnly), Memo: filled.Memo, Repeat: id, Month: month.Format("2006-01"), Name: filled.Name}
		for _, l := range filled.Lines {
			form.Lines = append(form.Lines, formLine{Account: l.AccountID, Department: l.DepartmentID, Center: l.CostCenterID, Debit: notZero(l.Debit), Credit: notZero(l.Credit)})
		}
	}
	h.showForm(w, r, companyID, http.StatusOK, form, nil)
}

func notZero(amount string) string {
	if strings.Trim(amount, "0.") == "" {
		return ""
	}
	return amount
}

func (h *Handler) showForm(w http.ResponseWriter, r *http.Request, companyID int64, status int, form journalForm, problem error) {
	data := map[string]any{"Form": form, "Blank": formLine{}}
	if h.db != nil {
		for name, query := range map[string]string{
			"Accounts": journalAccountsSQL + ` ORDER BY a.code`, "Departments": journalDepartmentsSQL + ` ORDER BY d.code`, "CostCenters": journalCentersSQL + ` ORDER BY c.code`,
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
	}
	for len(form.Lines) < 4 {
		form.Lines = append(form.Lines, formLine{})
	}
	data["Form"] = form
	if problem != nil {
		data["Problem"] = shared.UserMessage(problem)
	}
	token := ""
	if h.csrf != nil {
		token, _ = h.csrf.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
	}
	if err := h.templates.RenderStatus(w, "pages/accounting/journal_form.html", view.TemplateData{Title: "Jurnal baru / New journal entry", CSRFToken: token, CurrentPath: "/accounting/journals", Data: data}, status); err != nil {
		h.logger.Error("render journal form", slog.Any("error", err))
	}
}

// Create posts what somebody has typed, and shows it again with the reason if it cannot be posted.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	companyID := sessionCompanyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "Select an active company first")
		return
	}
	form := readForm(r)
	entry, err := h.create(r, companyID, form)
	switch {
	case errors.Is(err, errForeignReference):
		h.showForm(w, r, companyID, http.StatusBadRequest, form, refuse("Akun, departemen, atau pusat biaya tidak tersedia di perusahaan ini / An account, department or cost center is not available in this company"))
	case errors.Is(err, errRepeatNotFound):
		h.repeatFailed(w, r, err)
	case err != nil:
		h.logger.Warn("post a manual journal", slog.Any("error", err))
		h.showForm(w, r, companyID, http.StatusBadRequest, form, err)
	default:
		said := shared.FlashMessage{Kind: "success", Message: fmt.Sprintf("Jurnal #%[1]d diposting / Journal #%[1]d was posted", entry.Number)}
		// Corrections may go into a month that is closed for everything else. Whoever mistyped the date should notice.
		if month, soft := h.softClosed(r.Context(), companyID, entry); soft {
			said = shared.FlashMessage{Kind: "warning", Message: fmt.Sprintf("Jurnal #%[1]d masuk ke %[2]s, yang sudah ditutup sementara / Journal #%[1]d went into %[2]s, which is closed except for corrections", entry.Number, month)}
		}
		addFlash(r, said.Kind, said.Message)
		http.Redirect(w, r, entryPath(entry.ID), http.StatusSeeOther)
	}
}

func (h *Handler) create(r *http.Request, companyID int64, form journalForm) (JournalEntry, error) {
	date, err := time.Parse(time.DateOnly, form.Date)
	if err != nil {
		return JournalEntry{}, shared.ErrInvalidDay
	}
	lines, err := form.lines(companyID)
	if err != nil {
		return JournalEntry{}, err
	}
	if err := h.checkReferences(r.Context(), companyID, lines); err != nil {
		return JournalEntry{}, err
	}
	// The month is that of the day. A program may still name it.
	period := shared.FormID(r.PostFormValue("period_id"))
	if period <= 0 && h.db != nil {
		if period, err = sqlc.New(h.db).PeriodOfDay(r.Context(), sqlc.PeriodOfDayParams{CompanyID: companyID, Day: day(date)}); err != nil {
			return JournalEntry{}, err
		}
		if period == 0 {
			return JournalEntry{}, refuse("Belum ada periode buku untuk tanggal ini / There is no accounting period for this day yet")
		}
	}
	input := PostingInput{CompanyID: companyID, PeriodID: period, Date: date, SourceModule: manualSourceModule, SourceID: uuid.New(), Memo: form.Memo, PostedBy: sessionActorID(r), Lines: lines}
	if form.Repeat > 0 && h.repeats != nil {
		month, err := time.Parse("2006-01", form.Month)
		if err != nil {
			return JournalEntry{}, shared.ErrInvalidDay
		}
		if !monthOf(date).Equal(month) {
			return JournalEntry{}, refuse("Tanggalnya harus dalam bulan yang jatuh tempo / The date has to be in the month that is due")
		}
		return h.repeats.Post(r.Context(), companyID, input.PostedBy, form.Repeat, month, input, form.Remember)
	}
	if key := shared.Once(shared.OnceOnly(r, "journal")); key != "" {
		input.SourceID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("journal:"+key)) // a source has one entry
	}
	entry, err := h.service.PostJournal(r.Context(), input)
	if errors.Is(err, accountingshared.ErrSourceAlreadyLinked) {
		err = shared.ErrSentTwice
	}
	return entry, err
}

// softClosed says whether an entry went into a month that takes corrections only.
func (h *Handler) softClosed(ctx context.Context, companyID int64, entry JournalEntry) (month string, soft bool) {
	if h.db == nil {
		return "", false
	}
	if err := h.db.QueryRow(ctx, `SELECT p.code,ledger_period_status(p.id,ARRAY[$2::bigint])='CLOSED' FROM periods p WHERE p.id=$1`, entry.PeriodID, companyID).Scan(&month, &soft); err != nil {
		h.logger.Error("month of a journal", slog.Any("error", err))
	}
	return month, soft
}

// entryNames are the words for the numbers in an entry.
type entryNames struct {
	sqlc.JournalEntryNamesRow
	Lines map[int64]sqlc.JournalLineNamesRow
}

func (h *Handler) names(ctx context.Context, companyID int64, entry JournalEntry) (names entryNames) {
	if h.db == nil {
		return names
	}
	q := sqlc.New(h.db)
	var err error
	if names.JournalEntryNamesRow, err = q.JournalEntryNames(ctx, sqlc.JournalEntryNamesParams{ID: entry.ID, CompanyID: companyID}); err == nil {
		var lines []sqlc.JournalLineNamesRow
		lines, err = q.JournalLineNames(ctx, entry.ID)
		names.Lines = make(map[int64]sqlc.JournalLineNamesRow, len(lines))
		for _, l := range lines {
			names.Lines[l.ID] = l
		}
	}
	if err != nil {
		h.logger.Error("names of a journal", slog.Any("error", err)) // the page shows the numbers
	}
	return names
}

const repeatsPath = "/accounting/journals/repeating"

// listRepeats shows what is due, and all journals that come again.
func (h *Handler) listRepeats(w http.ResponseWriter, r *http.Request) {
	due, all, err := h.repeats.Overview(r.Context(), sessionCompanyID(r))
	if err != nil {
		h.logger.Error("list repeating journals", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	var flash *shared.FlashMessage
	sess := shared.SessionFromContext(r.Context())
	if sess != nil {
		flash = sess.PopFlash()
	}
	token := ""
	if h.csrf != nil {
		token, _ = h.csrf.EnsureToken(r.Context(), sess)
	}
	if err := h.templates.Render(w, "pages/accounting/journal_repeats.html", view.TemplateData{Title: "Jurnal berulang / Repeating journals", CSRFToken: token, Flash: flash, CurrentPath: "/accounting/journals", Data: map[string]any{"Due": due, "All": all}}); err != nil {
		h.logger.Error("render repeating journals", slog.Any("error", err))
	}
}

func termsOf(r *http.Request) (Terms, error) {
	terms := Terms{Name: r.PostFormValue("name")}
	terms.Day, _ = strconv.Atoi(strings.TrimSpace(r.PostFormValue("day")))
	if last := strings.TrimSpace(r.PostFormValue("last_month")); last != "" {
		month, err := time.Parse("2006-01", last)
		if err != nil {
			return terms, refuse("Tulis bulan sebagai 2026-12 / Write a month as 2026-12")
		}
		terms.Last = month
	}
	return terms, nil
}

// onRepeat is a button about a repetition, or about the entry that shall come again.
func (h *Handler) onRepeat(done string, do func(r *http.Request, companyID, actorID, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, actorID, companyID, ok := h.actionContext(w, r)
		if !ok {
			return
		}
		if err := do(r, companyID, actorID, id); err != nil {
			h.repeatFailed(w, r, err)
			return
		}
		addFlash(r, "success", done)
		http.Redirect(w, r, repeatsPath, http.StatusSeeOther)
	}
}

func (h *Handler) repeatFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, shared.ErrNotFound) || errors.Is(err, accountingshared.ErrJournalNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.Warn("repeating journal", slog.Any("error", err))
	addFlash(r, "error", shared.UserMessage(err))
	http.Redirect(w, r, repeatsPath, http.StatusSeeOther)
}
