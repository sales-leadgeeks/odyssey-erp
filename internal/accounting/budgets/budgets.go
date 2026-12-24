// Package budgets keeps the budget of a company: an amount for each income and expense
// account and month, which the report of budget and actual compares with the ledger.
package budgets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var (
	errAccount = errors.New("budgets: account has no budget")
	errChanged = errors.New("budgets: amount has been changed since")
	errAmount  = errors.New("budgets: amount is not valid")
)

func init() {
	shared.RegisterUserSafeMessage(errChanged, "Seseorang telah mengubah anggaran ini sejak halaman dibuka; belum ada yang disimpan / Somebody has changed this budget since the page was opened; nothing has been saved")
	shared.RegisterUserSafeMessage(errAmount, "Masukkan angka biasa dengan paling banyak dua desimal, misalnya 1250.50 / Enter a plain number with at most two decimals, such as 1250.50")
}

// Handler serves the pages.
type Handler struct {
	logger    *slog.Logger
	pool      *pgxpool.Pool
	templates *view.Engine
	csrf      *shared.CSRFManager
	audit     *shared.AuditLogger
}

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, pool *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager) *Handler {
	return &Handler{logger: logger, pool: pool, templates: templates, csrf: csrf, audit: shared.NewAuditLogger(pool)}
}

// MountRoutes registers the pages. Changing is a POST, for which the ledger asks for
// the permission to edit.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/", h.list)
	r.Get("/{id}", h.account)
	r.Post("/{id}", h.save)
}

// budgeted is the condition that company $1 can have a budget for account a.
const budgeted = `(a.company_id IS NULL OR a.company_id=$1) AND a.type::text IN ('REVENUE','EXPENSE')`

type line struct {
	ID               int64
	Code, Name, Type string
	Total            string
	Months           int
}

func (h *Handler) company(r *http.Request) (company, user int64) {
	if identity, ok := shared.IdentityFromContext(r.Context()); ok {
		return identity.CompanyID, identity.UserID
	}
	return 0, 0
}

// yearOf reads the year of the address, or the present one.
func yearOf(values url.Values) int {
	if year, err := strconv.Atoi(values.Get("year")); err == nil && year >= 1900 && year <= 9999 {
		return year
	}
	return time.Now().Year()
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	company, _ := h.company(r)
	year := yearOf(r.URL.Query())
	rows, err := h.pool.Query(r.Context(), `SELECT a.id,a.code,a.name,a.type::text,COALESCE(SUM(b.amount),0)::text,COUNT(b.id)::int FROM accounts a
		LEFT JOIN accounting_budgets b ON b.account_id=a.id AND b.company_id=$1 AND b.period_year=$2
		WHERE `+budgeted+` AND (a.is_active OR b.id IS NOT NULL) GROUP BY a.id ORDER BY a.type::text DESC,a.code`, company, year)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	lines, err := pgx.CollectRows(rows, pgx.RowToStructByPos[line])
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/accounting/budgets.html", "Anggaran / Budget", http.StatusOK, map[string]any{"Lines": lines, "Year": year, "Before": year - 1, "After": year + 1})
}

// month is a field of the form: what it holds, and what it held when it was opened.
type month struct {
	Number         int
	Name           string
	Amount, Opened string
}

func (h *Handler) account(w http.ResponseWriter, r *http.Request) {
	h.accountPage(w, r, yearOf(r.URL.Query()), nil, nil)
}

// accountPage shows the twelve months of an account; sent is a form that was refused.
func (h *Handler) accountPage(w http.ResponseWriter, r *http.Request, year int, sent []month, problem error) {
	company, _ := h.company(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	var account line
	err := h.pool.QueryRow(r.Context(), `SELECT a.id,a.code,a.name,a.type::text FROM accounts a WHERE a.id=$2 AND `+budgeted, company, id).Scan(&account.ID, &account.Code, &account.Name, &account.Type)
	if errors.Is(err, pgx.ErrNoRows) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	stored, err := months(r.Context(), h.pool, company, id, year)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	status := http.StatusOK
	data := map[string]any{"Account": account, "Year": year, "Before": year - 1, "After": year + 1, "Months": stored}
	if problem != nil {
		status, data["Error"], data["Months"] = http.StatusBadRequest, shared.UserSafeMessage(problem), sent
		if errors.Is(problem, errChanged) {
			// Shown as they are now, or the next attempt would be refused as well.
			status, data["Months"] = http.StatusConflict, stored
		}
	}
	h.render(w, r, "pages/accounting/budget_account.html", account.Code+" "+account.Name, status, data)
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func months(ctx context.Context, db querier, company, account int64, year int) ([]month, error) {
	rows, err := db.Query(ctx, `SELECT m::int,COALESCE(b.amount::text,'') FROM generate_series(1,12) m
		LEFT JOIN accounting_budgets b ON b.company_id=$1 AND b.account_id=$2 AND b.period_year=$3 AND b.period_month=m ORDER BY m`, company, account, year)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (month, error) {
		var m month
		err := row.Scan(&m.Number, &m.Amount)
		m.Name, m.Opened = time.Month(m.Number).String(), m.Amount
		return m, err
	})
}

// save stores the months that were changed on the page. An empty month has no budget.
// A yearly amount, if one is entered, is spread over the twelve months first.
func (h *Handler) save(w http.ResponseWriter, r *http.Request) {
	company, user := h.company(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	year, err := strconv.Atoi(r.PostForm.Get("year"))
	if err != nil || year < 1900 || year > 9999 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Tahun tidak sah / The year is not valid")
		return
	}
	sent := make([]month, 12)
	var problem error
	for i := range sent {
		field := strconv.Itoa(i + 1)
		sent[i] = month{Number: i + 1, Name: time.Month(i + 1).String(), Amount: strings.TrimSpace(r.PostForm.Get("month_" + field)), Opened: r.PostForm.Get("opened_" + field)}
		if _, err := cents(sent[i].Amount); sent[i].Amount != "" && err != nil {
			problem = err
		}
	}
	whole := strings.TrimSpace(r.PostForm.Get("whole_year"))
	if whole != "" {
		spread, err := spreadOver(whole, len(sent))
		if err != nil {
			problem = err
		}
		for i := range spread {
			sent[i].Amount = spread[i]
		}
	}
	if problem == nil {
		problem = h.store(r.Context(), company, user, id, year, sent, whole != "")
	}
	switch {
	case errors.Is(problem, errAccount):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case errors.Is(problem, errChanged), errors.Is(problem, errAmount):
		h.accountPage(w, r, year, sent, problem)
	case problem != nil:
		h.fail(w, r, problem)
	default:
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Anggaran disimpan / Budget saved"})
		}
		http.Redirect(w, r, "/accounting/budgets?year="+strconv.Itoa(year), http.StatusSeeOther)
	}
}

func (h *Handler) store(ctx context.Context, company, user, account int64, year int, sent []month, whole bool) error {
	return pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		// One change of the budget of an account at a time, also of months without one.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("budget:%d:%d:%d", company, account, year)); err != nil {
			return err
		}
		var known bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND `+budgeted+`)`, company, account).Scan(&known); err != nil {
			return err
		}
		if !known {
			return errAccount
		}
		stored, err := months(ctx, tx, company, account, year)
		if err != nil {
			return err
		}
		changes := map[string]any{}
		for i, m := range sent {
			untouched := same(m.Amount, m.Opened) || same(m.Amount, stored[i].Amount)
			// The parts of a year only add up to it if every month is as it was shown.
			if (whole || !untouched) && !same(m.Opened, stored[i].Amount) {
				return errChanged
			}
			if untouched {
				continue
			}
			if m.Amount == "" {
				_, err = tx.Exec(ctx, `DELETE FROM accounting_budgets WHERE company_id=$1 AND account_id=$2 AND period_year=$3 AND period_month=$4`, company, account, year, m.Number)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO accounting_budgets(company_id,account_id,period_year,period_month,amount) VALUES($1,$2,$3,$4,$5::numeric)
					ON CONFLICT (company_id,account_id,period_year,period_month) DO UPDATE SET amount=EXCLUDED.amount,updated_at=NOW()`, company, account, year, m.Number, m.Amount)
			}
			if err != nil {
				return err
			}
			changes[strconv.Itoa(m.Number)] = []string{stored[i].Amount, m.Amount}
		}
		if len(changes) == 0 {
			return nil
		}
		return h.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: user, Action: "budget.changed", Entity: "account", EntityID: strconv.FormatInt(account, 10), Meta: map[string]any{"company_id": company, "year": year, "months": changes}})
	})
}

// same reports whether two fields hold the same amount, or both none.
func same(a, b string) bool {
	x, errX := cents(a)
	y, errY := cents(b)
	return a == b || errX == nil && errY == nil && x == y
}

// largest is what the column holds: twelve digits before the decimals.
const largest = 1e14

// cents reads an amount as a whole number of cents.
func cents(text string) (int64, error) {
	text, err := shared.ParseAmountText(text)
	if err != nil {
		return 0, errAmount
	}
	whole, decimals, _ := strings.Cut(text, ".")
	if len(decimals) > 2 {
		return 0, errAmount
	}
	value, err := strconv.ParseInt(whole+(decimals + "00")[:2], 10, 64)
	if err != nil || value >= largest || value <= -largest {
		return 0, errAmount
	}
	return value, nil
}

func fromCents(value int64) string {
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	decimals := strconv.FormatInt(value%100, 10)
	if len(decimals) < 2 {
		decimals = "0" + decimals
	}
	return sign + strconv.FormatInt(value/100, 10) + "." + decimals
}

// spreadOver divides an amount into equal parts; the cents that are left over go to
// the last one, so that the parts add up to it.
func spreadOver(text string, parts int) ([]string, error) {
	value, err := cents(text)
	if err != nil {
		return nil, err
	}
	each := value / int64(parts)
	out := make([]string, parts)
	for i := range out {
		out[i] = fromCents(each)
	}
	out[parts-1] = fromCents(value - each*int64(parts-1))
	return out, nil
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.ErrorContext(r.Context(), "budget", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, status int, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.fail(w, r, err)
	}
}
