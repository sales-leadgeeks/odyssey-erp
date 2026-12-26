package sourcing

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// The rights that these pages ask for. Whoever manages contracts or scorecards may do every step but the approval.
const (
	permContractCreate    = "procurement.contract.create"
	permContractSubmit    = "procurement.contract.submit"
	permContractApprove   = "procurement.contract.approve"
	permContractTerminate = "procurement.contract.terminate"
	permDifferenceView    = "procurement.variance.view"
	permDifferenceAccept  = "procurement.variance.approve"
	permScoreJudge        = "procurement.supplier_rating.create"
	permScorePublish      = "procurement.supplier_rating.publish"
)

// Handler serves the pages below /procurement that are about suppliers.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	choices   *choices.Service
	templates *view.Engine
	rbac      rbac.Middleware
	mailer    Mailer
}

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, service *Service, offered *choices.Service, templates *view.Engine, rbac rbac.Middleware, mailer Mailer) *Handler {
	return &Handler{logger: logger, service: service, choices: offered, templates: templates, rbac: rbac, mailer: mailer}
}

// MountRoutes registers the routes below /procurement.
func (h *Handler) MountRoutes(r chi.Router) {
	contracts, managed := h.rbac, shared.PermProcurementContractManage
	r.With(contracts.RequireAny(shared.PermProcurementContractView, managed)).Get("/contracts", h.listContracts)
	r.With(contracts.RequireAny(shared.PermProcurementContractView, managed)).Get("/contracts/{id}", h.showContract)
	r.Group(func(r chi.Router) {
		r.Use(contracts.RequireAny(permContractCreate, managed))
		r.Get("/contracts/new", h.newContract)
		r.Post("/contracts", h.saveContract)
		r.Get("/contracts/{id}/edit", h.editContract)
		r.Post("/contracts/{id}/edit", h.saveContract)
		r.Post("/contracts/{id}/versions", h.newVersion)
	})
	for name, permissions := range map[string][]string{"submit": {permContractSubmit, managed}, "withdraw": {permContractCreate, permContractSubmit, managed}, "cancel": {permContractCreate, managed}, "approve": {permContractApprove}, "reject": {permContractApprove}, "terminate": {permContractTerminate, managed}} {
		r.With(contracts.RequireAny(permissions...)).Post("/contracts/{id}/"+name, h.moveContract(name))
	}

	r.With(h.rbac.RequireAll("procurement.edit")).Get("/pos/terms", h.terms)
	r.With(h.rbac.RequireAny(permDifferenceView, permDifferenceAccept)).Get("/differences", h.listDifferences)
	r.With(h.rbac.RequireAll(permDifferenceAccept)).Post("/pos/{id}/differences/accept", h.acceptDifferences)

	h.mountRequests(r)

	scores, rates := []string{shared.PermSupplierRatingView, shared.PermSupplierRatingManage}, shared.PermSupplierRatingManage
	r.With(h.rbac.RequireAny(scores...)).Get("/scorecards", h.listScorecards)
	r.With(h.rbac.RequireAny(scores...)).Get("/scorecards/{id}", h.showScorecard)
	r.With(h.rbac.RequireAny(permScoreJudge, rates)).Post("/scorecards/{id}/judge", h.scoreStep("Penilaian disimpan / The judgement was saved", func(r *http.Request, by Actor, id int64, was string) error {
		return h.service.Judge(r.Context(), by, id, was, r.PostFormValue("score"), r.PostFormValue("note"))
	}))
	r.With(h.rbac.RequireAny(permScoreJudge, rates)).Post("/scorecards/{id}/measure", h.scoreStep("Dihitung lagi / It was measured again", func(r *http.Request, by Actor, id int64, was string) error {
		return h.service.MeasureAgain(r.Context(), by, id, was)
	}))
	r.With(h.rbac.RequireAny(permScorePublish, rates)).Post("/scorecards/{id}/publish", h.scoreStep("Diterbitkan; tidak dapat diubah lagi / It was published; nothing changes any more", func(r *http.Request, by Actor, id int64, was string) error {
		return h.service.PublishScore(r.Context(), by, id, was)
	}))

	r.With(h.rbac.RequireAll(shared.PermApprovalsPolicyAdmin)).Get("/settings", h.showSettings)
	r.With(h.rbac.RequireAll(shared.PermApprovalsPolicyAdmin)).Post("/settings", h.saveSettings)
}

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func pathID(r *http.Request) int64 { return shared.FormID(chi.URLParam(r, "id")) }

// may tells templates what the viewer is allowed to do, by the last part of a permission or by a name of its own.
func (h *Handler) may(r *http.Request) func(permissions ...string) bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "permissions for suppliers", slog.Any("error", err))
	}
	return func(permissions ...string) bool {
		return slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
	}
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, "pages/procurement/"+page+".html", view.TemplateData{Title: title, CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render a page of suppliers", slog.String("page", page), slog.Any("error", err))
	}
}

// fail answers when a page cannot be shown.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) || errors.Is(err, procurement.ErrNoOrder) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "suppliers", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page and says there how it went.
func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, page, done string, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		h.logger.WarnContext(r.Context(), "suppliers", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, page, http.StatusSeeOther)
}

// field reads a text of a form.
func field(r *http.Request, name string) string { return strings.TrimSpace(r.PostFormValue(name)) }

// typed is a form as somebody filled it in.
func typed(r *http.Request) map[string]string {
	values := map[string]string{}
	for name := range r.PostForm {
		values[name] = field(r, name)
	}
	return values
}

// column reads the value of a line of a form.
func column(r *http.Request, name string, line int) string {
	if values := r.PostForm[name]; line < len(values) {
		return strings.TrimSpace(values[line])
	}
	return ""
}

func currencyOf(text string) (string, error) {
	currency, err := fx.Currency(text)
	if err != nil {
		return "", refuse("Mata uang ditulis dengan tiga huruf / A currency has three letters")
	}
	return currency, nil
}

// amount reads a price or an amount of money, and quantity how many of something; both are exact.
func amount(text string) (fx.Decimal, error) { return read(shared.ParseMoneyText(text)) }

func quantity(text string) (fx.Decimal, error) { return read(shared.ParseAmountText(text)) }

func read(text string, err error) (fx.Decimal, error) {
	if err != nil {
		return fx.Decimal{}, err
	}
	value, err := fx.ParseDecimal(text)
	if err == nil && value.Cmp(nothing) < 0 {
		return value, refuse("nilainya tidak boleh negatif / it cannot be negative")
	}
	return value, err
}

// inLine says in which line of a form something is wrong.
func inLine(line int, what, thing string, err error) error {
	indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
	return choices.Problem(line, what+": "+indonesian, thing+": "+english)
}

func dayText(day time.Time) string {
	if day.IsZero() {
		return ""
	}
	return day.Format(time.DateOnly)
}

func idText(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// base is the currency of the books of the company.
func (s *Service) base(ctx context.Context, companyID int64) (string, error) {
	return s.q.CompanyCurrency(ctx, companyID)
}

// pageOf reads which part of a long list is asked for.
func pageOf(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return min(max(page, 1), 100000)
}

// parts are the links to the part of a list before and after this one.
func parts(data map[string]any, page int, more bool) {
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
}
