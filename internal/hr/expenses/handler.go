package expenses

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// HandlerService is the subset of *Service used by the HR admin page.
type HandlerService interface {
	ListAll(ctx context.Context, companyID int64, f Filter) ([]Claim, error)
	RetryApply(ctx context.Context, companyID, claimID, actorID int64) error
	Books(ctx context.Context, companyID, userID int64) (Books, error)
	SetPayable(ctx context.Context, companyID, actorID, accountID int64) error
	SaveCategory(ctx context.Context, companyID, actorID int64, name string, accountID int64, active bool) error
	Post(ctx context.Context, companyID, claimID, actorID, accountID int64, day time.Time) error
	Withdraw(ctx context.Context, companyID, claimID, actorID int64, reason string) error
	Settle(ctx context.Context, companyID, actorID int64, claims []int64, until time.Time, reason string) (count int64, amount string, err error)
	Unsettle(ctx context.Context, companyID, actorID int64, at time.Time, reason string) error
	Pay(ctx context.Context, companyID, actorID, bankAccountID int64, claims []int64, day time.Time) error
	UndoPayment(ctx context.Context, companyID, paymentID, actorID int64, reason string) error
}

// Handler serves /hr/expenses, the HR admin view of expense claims.
// Decisions happen in /approvals; this page lists claims and re-runs a
// failed apply.
type Handler struct {
	logger    *slog.Logger
	service   HandlerService
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
}

// NewHandler builds a Handler.
func NewHandler(l *slog.Logger, s HandlerService, t *view.Engine, c *shared.CSRFManager, r rbac.Middleware) *Handler {
	if l == nil {
		l = slog.Default()
	}
	return &Handler{logger: l, service: s, templates: t, csrf: c, rbac: r}
}

// MountRoutes mounts /hr/expenses.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermHRExpenseAdmin))
		r.Get("/", h.list)
		r.Post("/{id}/retry", h.retry)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermHRExpensePay))
		r.Get("/payments", h.books)
		r.Post("/payments", h.act("Pembayaran dicatat / The payment was recorded", func(ctx context.Context, a action) error {
			return h.service.Pay(ctx, a.company, a.user, number(a.r.PostFormValue("bank_account_id")), a.claims(), a.day("day"))
		}))
		r.Post("/payments/{id}/undo", h.act("Pembayaran dibatalkan / The payment was undone", func(ctx context.Context, a action) error {
			return h.service.UndoPayment(ctx, a.company, a.id, a.user, a.r.PostFormValue("reason"))
		}))
		r.Post("/{id}/post", h.act("Klaim dicatat di pembukuan / The claim was posted", func(ctx context.Context, a action) error {
			return h.service.Post(ctx, a.company, a.id, a.user, number(a.r.PostFormValue("account_id")), a.day("day"))
		}))
		r.Post("/{id}/withdraw", h.act("Klaim ditarik / The claim was withdrawn", func(ctx context.Context, a action) error {
			return h.service.Withdraw(ctx, a.company, a.id, a.user, a.r.PostFormValue("reason"))
		}))
		r.Post("/settle", h.tell(func(ctx context.Context, a action) (string, error) {
			count, amount, err := h.service.Settle(ctx, a.company, a.user, a.claims(), a.day("until"), a.r.PostFormValue("reason"))
			return fmt.Sprintf("%d klaim, Rp %s, ditandai sudah dibayar / %d claims, Rp %s, were marked as paid", count, amount, count, amount), err
		}))
		r.Post("/settle/undo", h.act("Tanda sudah dibayar dibatalkan / The claims are open again", func(ctx context.Context, a action) error {
			at, err := time.Parse(time.RFC3339Nano, a.r.PostFormValue("at"))
			if err != nil {
				return shared.ErrInvalidInput
			}
			return h.service.Unsettle(ctx, a.company, a.user, at, a.r.PostFormValue("reason"))
		}))
		r.Post("/settings", h.act("Pengaturan disimpan / The settings were saved", func(ctx context.Context, a action) error {
			return h.service.SetPayable(ctx, a.company, a.user, number(a.r.PostFormValue("payable_account_id")))
		}))
		r.Post("/categories", h.act("Kategori disimpan / The category was saved", func(ctx context.Context, a action) error {
			return h.service.SaveCategory(ctx, a.company, a.user, a.r.PostFormValue("name"), number(a.r.PostFormValue("account_id")), a.r.PostFormValue("active") != "false")
		}))
	})
}

// flashError shows "hr: ..." domain errors (including finalizer apply
// errors returned by RetryApply) to the user and hides the rest.
func flashError(err error) string {
	msg := err.Error()
	if strings.HasPrefix(msg, "hr: ") {
		if trimmed := strings.TrimSpace(strings.TrimPrefix(msg, "hr: ")); trimmed != "" {
			return strings.ToUpper(trimmed[:1]) + trimmed[1:]
		}
	}
	return shared.UserMessage(err)
}

func parseDate(v string) *time.Time {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(v))
	if err != nil {
		return nil
	}
	return &t
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ident, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
		return
	}
	q := r.URL.Query()
	statusFilter := strings.ToUpper(strings.TrimSpace(q.Get("status")))
	switch statusFilter {
	case StatusPending, StatusApproved, StatusRejected, StatusCancelled:
	default:
		statusFilter = ""
	}
	search := strings.TrimSpace(q.Get("q"))
	from, to := parseDate(q.Get("from")), parseDate(q.Get("to"))
	fromValue, toValue := "", ""
	if from != nil {
		fromValue = from.Format("2006-01-02")
	}
	if to != nil {
		toValue = to.Format("2006-01-02")
	}

	claims, err := h.service.ListAll(r.Context(), ident.CompanyID, Filter{Status: statusFilter, Search: search, From: from, To: to})
	if err != nil {
		h.logger.Error("list expense claims", slog.Any("error", err))
	}

	s := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), s)
	if rerr := h.templates.Render(w, "pages/hr/expenses.html", view.TemplateData{
		Title:       "Expense Claims",
		CurrentPath: r.URL.Path,
		CSRFToken:   token,
		Flash:       s.PopFlash(),
		Data: map[string]any{
			"Claims":       claims,
			"StatusFilter": statusFilter,
			"Search":       search,
			"From":         fromValue,
			"To":           toValue,
			"Filtered":     statusFilter != "" || search != "" || fromValue != "" || toValue != "",
			"Error":        err,
		},
	}); rerr != nil {
		h.logger.Error("render expense claims page", slog.Any("error", rerr))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	ident, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := h.service.RetryApply(r.Context(), ident.CompanyID, id, ident.UserID)
	s := shared.SessionFromContext(r.Context())
	if err != nil {
		s.AddFlash(shared.FlashMessage{Kind: "error", Message: flashError(err)})
	} else {
		s.AddFlash(shared.FlashMessage{Kind: "success", Message: "Expense claim decision applied; check the claim status"})
	}
	http.Redirect(w, r, "/hr/expenses", http.StatusSeeOther)
}

// action is a posted form of somebody in a company.
type action struct {
	r                 *http.Request
	company, user, id int64
}

func number(raw string) int64 {
	n, _ := strconv.ParseInt(raw, 10, 64)
	return n
}

func (a action) day(field string) time.Time {
	if day := parseDate(a.r.PostFormValue(field)); day != nil {
		return *day
	}
	return time.Time{}
}

func (a action) claims() (ids []int64) {
	for _, raw := range a.r.PostForm["claim"] {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// act does something and goes back to the page for posting and paying, with a message.
func (h *Handler) act(message string, do func(ctx context.Context, a action) error) http.HandlerFunc {
	return h.tell(func(ctx context.Context, a action) (string, error) { return message, do(ctx, a) })
}

// tell is act with a message that depends on what was done.
func (h *Handler) tell(do func(ctx context.Context, a action) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ident, ok := shared.IdentityFromContext(r.Context())
		if !ok {
			shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
			return
		}
		if err := r.ParseForm(); err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		message, err := do(r.Context(), action{r: r, company: ident.CompanyID, user: ident.UserID, id: id})
		flash := shared.FlashMessage{Kind: "success", Message: message}
		if err != nil {
			h.logger.Warn("expense claims", slog.String("path", r.URL.Path), slog.Any("error", err))
			flash = shared.FlashMessage{Kind: "error", Message: flashError(err)}
		}
		shared.SessionFromContext(r.Context()).AddFlash(flash)
		http.Redirect(w, r, "/hr/expenses/payments", http.StatusSeeOther)
	}
}

// books shows what is approved and not paid, the latest payments, and the settings.
func (h *Handler) books(w http.ResponseWriter, r *http.Request) {
	ident, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, shared.ErrUnauthorized.Error())
		return
	}
	books, err := h.service.Books(r.Context(), ident.CompanyID, ident.UserID)
	if err != nil {
		h.logger.Error("expense claims to post and pay", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("expense claims to post and pay", slog.Any("error", err))
	}
	s := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), s)
	if err := h.templates.Render(w, "pages/hr/expense_payments.html", view.TemplateData{Title: "Expense claims", CurrentPath: r.URL.Path, CSRFToken: token, Flash: s.PopFlash(),
		Data: map[string]any{"Books": books, "SeesAll": slices.Contains(granted, shared.PermHRExpenseAdmin), "SeesReceipts": slices.Contains(granted, shared.PermDocumentsView), "Today": shared.BusinessToday().Format(time.DateOnly)}}); err != nil {
		h.logger.Error("render expense payments page", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}
