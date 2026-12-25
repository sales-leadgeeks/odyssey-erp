// Package rates is the page of the exchange rates that documents use.
package rates

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var (
	errCurrency = errors.New("rates: currency")
	errDate     = errors.New("rates: date")
	errReason   = errors.New("rates: reason")
	errRate     = errors.New("rates: rate is too large")
)

func init() {
	shared.RegisterUserSafeMessage(errCurrency, "Isi kode tiga huruf dari mata uang lain, misalnya USD / Enter the three-letter code of another currency, such as USD")
	shared.RegisterUserSafeMessage(errDate, "Pilih tanggal dari tahun 2000 sampai hari ini / Choose a date from 2000 up to today")
	shared.RegisterUserSafeMessage(errRate, "Kurs terlalu besar; periksa arahnya / The rate is too large; check its direction")
	shared.RegisterUserSafeMessage(errReason, "Tulis sumber atau alasan kurs ini / Enter the source of or the reason for this rate")
	shared.RegisterUserSafeMessage(fx.ErrInvalidRate, "Kurs harus lebih dari nol / The rate must be more than zero")
}

// Handler shows the rates and takes the ones that somebody enters.
type Handler struct {
	logger    *slog.Logger
	pool      *pgxpool.Pool
	templates *view.Engine
}

// NewHandler returns the handler of the exchange-rate page.
func NewHandler(logger *slog.Logger, pool *pgxpool.Pool, templates *view.Engine) *Handler {
	return &Handler{logger: logger, pool: pool, templates: templates}
}

// MountRoutes registers the page. All companies use the same rates, so entering
// one takes the right to change what they share as well.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { h.page(w, r, nil, http.StatusOK) })
	r.Post("/", h.enter)
}

type row struct {
	Day              time.Time
	Base, Quote      string
	Rate             string
	Source, Referred string
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, problem error, status int) {
	ctx := r.Context()
	rows, err := h.pool.Query(ctx, `SELECT rate_date, base_currency, quote_currency, TRIM_SCALE(rate)::text, source, COALESCE(source_reference,'') FROM fx_daily_rates
		WHERE ($1='' OR quote_currency=UPPER($1) OR base_currency=UPPER($1)) ORDER BY rate_date DESC, base_currency, quote_currency, source LIMIT 100`, strings.TrimSpace(r.URL.Query().Get("currency")))
	var rates []row
	if err == nil {
		rates, err = pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	}
	var bases []string
	if err == nil {
		err = h.pool.QueryRow(ctx, `SELECT COALESCE(ARRAY_AGG(DISTINCT base_currency ORDER BY base_currency), '{}') FROM companies`).Scan(&bases)
	}
	if err != nil {
		h.logger.Error("list exchange rates", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	message := ""
	if problem != nil {
		message = shared.UserSafeMessage(problem)
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(ctx); sess != nil {
		flash = sess.PopFlash()
	}
	data := map[string]any{"Rates": rates, "Bases": bases, "Currency": r.URL.Query().Get("currency"), "MayEnter": mdshared.ScopeFrom(ctx).Shared, "Error": message, "Today": time.Now().Format("2006-01-02"),
		"Form": map[string]string{"base": r.PostFormValue("base"), "quote": r.PostFormValue("quote"), "date": r.PostFormValue("date"), "rate": r.PostFormValue("rate"), "reason": r.PostFormValue("reason")}}
	if err := h.templates.RenderStatus(w, "pages/accounting/exchange_rates.html", view.TemplateData{Title: "Kurs / Exchange rates", CSRFToken: shared.CSRFTokenFromContext(ctx), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.Error("render exchange rates", slog.Any("error", err))
	}
}

func (h *Handler) enter(w http.ResponseWriter, r *http.Request) {
	scope := mdshared.ScopeFrom(r.Context())
	if !scope.Shared {
		shared.WriteHTTPError(w, http.StatusForbidden, shared.UserSafeMessage(mdshared.ErrSharedRecord))
		return
	}
	in, err := entered(r)
	if err == nil {
		var used bool
		if err = h.pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM companies WHERE base_currency=$1)`, in.Base).Scan(&used); err == nil && !used {
			err = errCurrency
		}
	}
	if err == nil {
		in.ActorID = scope.UserID
		err = fx.NewRepository(h.pool).EnterRate(r.Context(), in)
	}
	if err != nil {
		h.logger.Warn("enter exchange rate", slog.Any("error", err))
		h.page(w, r, err, http.StatusBadRequest)
		return
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Kurs disimpan / Rate saved"})
	}
	http.Redirect(w, r, "/accounting/exchange-rates", http.StatusSeeOther)
}

func entered(r *http.Request) (fx.EnteredRate, error) {
	in := fx.EnteredRate{Reason: strings.TrimSpace(r.PostFormValue("reason"))}
	var err error
	if in.Base, err = fx.Currency(r.PostFormValue("base")); err != nil {
		return in, errCurrency
	}
	if in.Quote, err = fx.Currency(r.PostFormValue("quote")); err != nil || in.Quote == in.Base {
		return in, errCurrency
	}
	if in.Day, err = time.Parse("2006-01-02", r.PostFormValue("date")); err != nil || in.Day.After(shared.BusinessToday()) || in.Day.Year() < 2000 {
		return in, errDate
	}
	text, err := shared.ParseAmountText(r.PostFormValue("rate"))
	if err != nil {
		return in, err
	}
	if in.Rate, err = fx.ParseDecimal(text); err != nil {
		return in, err
	}
	if in.Rate.Cmp(fx.MustDecimal("9999999999")) > 0 {
		return in, errRate
	}
	if in.Reason == "" {
		return in, errReason
	}
	return in, nil
}
