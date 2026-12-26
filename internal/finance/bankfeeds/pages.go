package bankfeeds

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where people say which bank accounts are fetched.
const Path = "/finance/bankfeeds"

// Pages is where people say which of their bank accounts are fetched from the bank, and see what came of it.
type Pages struct {
	pool      *pgxpool.Pool
	queries   *sqlc.Queries
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	fetch     func(ctx context.Context, companyID, connectionID int64) error // asks the worker
	providers []string
}

// NewPages builds the pages for the providers of an installation. Fetch asks the worker to fetch a connection.
func NewPages(pool *pgxpool.Pool, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager, providers *ProviderRouter, fetch func(ctx context.Context, companyID, connectionID int64) error) *Pages {
	return &Pages{pool: pool, queries: sqlc.New(pool), logger: logger, templates: templates, csrf: csrf, fetch: fetch, providers: providers.Providers()}
}

func (p *Pages) mount(r chi.Router) {
	r.Get("/", p.show)
	r.Post("/accounts", p.add)
	r.Post("/accounts/{id}/remove", p.remove)
	r.Post("/connections/{id}/fetch", p.fetchNow)
}

type linkForm struct{ Connection, Account, Number, From string }

func (p *Pages) show(w http.ResponseWriter, r *http.Request) {
	today := shared.BusinessToday()
	p.render(w, r, http.StatusOK, linkForm{From: today.AddDate(0, 0, 1-today.Day()).Format(time.DateOnly)}, "")
}

func (p *Pages) render(w http.ResponseWriter, r *http.Request, status int, form linkForm, problem string) {
	identity, _ := shared.IdentityFromContext(r.Context())
	accounts, err := p.queries.BankFeedAccounts(r.Context(), identity.CompanyID)
	var runs []sqlc.BankFeedRunsRow
	var connections []sqlc.BankFeedConnectionsRow
	var free []sqlc.BankAccountsWithoutFeedRow
	var automatic bool
	if err == nil {
		runs, err = p.queries.BankFeedRuns(r.Context(), identity.CompanyID)
	}
	if err == nil {
		connections, err = p.queries.BankFeedConnections(r.Context(), sqlc.BankFeedConnectionsParams{CompanyID: identity.CompanyID, Providers: p.providers})
	}
	if err == nil {
		free, err = p.queries.BankAccountsWithoutFeed(r.Context(), identity.CompanyID)
	}
	if err == nil {
		automatic, err = p.queries.FetchesBankFeeds(r.Context(), identity.CompanyID)
	}
	if err != nil {
		p.logger.ErrorContext(r.Context(), "bank feeds", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := p.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	data := map[string]any{"Accounts": accounts, "Runs": runs, "Connections": connections, "Free": free, "Automatic": automatic, "Form": form, "Problem": problem}
	if err := p.templates.RenderStatus(w, "pages/finance/bank_feeds.html", view.TemplateData{Title: "Mutasi dari bank / Transactions from the bank", CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		p.logger.ErrorContext(r.Context(), "bank feeds page", slog.Any("error", err))
	}
}

func (p *Pages) done(w http.ResponseWriter, r *http.Request, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, Path, http.StatusSeeOther)
}

var (
	accountNumber = regexp.MustCompile(`^[0-9A-Za-z]{1,34}$`)
	separators    = strings.NewReplacer(" ", "", "-", "", ".", "")
)

// add says that a bank account is fetched through a connection.
func (p *Pages) add(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	form := linkForm{Connection: r.PostFormValue("connection_id"), Account: r.PostFormValue("bank_account_id"), Number: strings.TrimSpace(r.PostFormValue("number")), From: r.PostFormValue("from")}
	if err := p.link(r.Context(), identity, form); err != nil {
		p.logger.WarnContext(r.Context(), "bank feed refused", slog.Int64("company_id", identity.CompanyID), slog.Any("error", err))
		p.render(w, r, http.StatusUnprocessableEntity, form, shared.UserMessage(err))
		return
	}
	p.done(w, r, "success", "Rekening dihubungkan / The account is connected")
}

func (p *Pages) link(ctx context.Context, by shared.RequestIdentity, form linkForm) error {
	connection, _ := strconv.ParseInt(form.Connection, 10, 64)
	account, _ := strconv.ParseInt(form.Account, 10, 64)
	today := shared.BusinessToday()
	from, err := time.Parse(time.DateOnly, form.From)
	switch {
	case connection <= 0 || account <= 0:
		return shared.NewValidationError("", "Pilih koneksi dan rekening / Choose a connection and an account")
	case err != nil || from.After(today) || from.Before(today.AddDate(-1, 0, 0)):
		return shared.NewValidationError("", "Isi hari pertama, paling lama setahun yang lalu / Enter the first day, a year ago at most")
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		linked, err := q.OpenBankFeed(ctx, sqlc.OpenBankFeedParams{CompanyID: by.CompanyID, ConnectionID: connection, Providers: p.providers})
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.NewValidationError("", "Koneksi ini tidak dapat dipakai / This connection cannot be used")
		}
		if err != nil {
			return err
		}
		known, err := q.BankAccountToFeed(ctx, sqlc.BankAccountToFeedParams{CompanyID: by.CompanyID, ID: account})
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.NewValidationError("", "Rekening ini tidak dapat dipakai / This account cannot be used")
		}
		if err != nil {
			return err
		}
		files, err := q.LastDayOfFiles(ctx, sqlc.LastDayOfFilesParams{BankAccountID: account, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if files.InfinityModifier == pgtype.Finite && !from.After(files.Time) {
			last := files.Time.Format("02 Jan 2006")
			return shared.NewValidationError("", "Rekening ini punya mutasi dari berkas sampai "+last+"; mulai sesudahnya, agar tidak ada yang masuk dua kali / This account has transactions of files until "+last+"; start after it, so that nothing comes twice")
		}
		number := separators.Replace(form.Number)
		if number == "" {
			number = separators.Replace(known)
		}
		if !accountNumber.MatchString(number) {
			return shared.NewValidationError("", "Isi nomor rekening seperti di bank / Enter the account number as the bank has it")
		}
		id, err := q.AddBankFeedAccount(ctx, sqlc.AddBankFeedAccountParams{ConnectionID: linked, BankAccountID: account, ExternalAccountID: number, StartsOn: pgtype.Date{Time: from, Valid: true}})
		var twice *pgconn.PgError
		if errors.As(err, &twice) && twice.Code == "23505" {
			return shared.NewValidationError("", "Rekening ini sudah dihubungkan / This account is connected already")
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "connect", Entity: "bank_feed_account", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"bank_account_id": account, "connection_id": connection, "number": number, "from": form.From}})
	})
}

// remove ends fetching. What came stays, and is known when somebody connects the account again.
func (p *Pages) remove(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
		account, err := sqlc.New(tx).RemoveBankFeedAccount(r.Context(), sqlc.RemoveBankFeedAccountParams{ID: id, CompanyID: identity.CompanyID})
		if err != nil {
			return err
		}
		return shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: identity.CompanyID, ActorID: identity.UserID, Action: "disconnect", Entity: "bank_feed_account", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"bank_account_id": account}})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case err != nil:
		p.logger.ErrorContext(r.Context(), "remove bank feed", slog.Any("error", err))
		p.done(w, r, "danger", shared.UserSafeMessage(err))
	default:
		p.done(w, r, "success", "Rekening ini tidak diambil lagi / This account is not fetched any more")
	}
}

func (p *Pages) fetchNow(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := p.fetch(r.Context(), identity.CompanyID, id); err != nil {
		p.logger.ErrorContext(r.Context(), "fetch bank feed", slog.Any("error", err))
		p.done(w, r, "danger", "Antrean pekerjaan tidak dapat dihubungi; coba lagi / The queue cannot be reached; try again")
		return
	}
	p.done(w, r, "success", "Mutasi sedang diambil; muat ulang halaman ini sebentar lagi / The transactions are being fetched; reload this page in a moment")
}
