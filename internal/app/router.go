package app

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/rates"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/revaluation"
	analytichttp "github.com/odyssey-erp/odyssey-erp/internal/analytics/http"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	audithttp "github.com/odyssey-erp/odyssey-erp/internal/audit/http"
	auth "github.com/odyssey-erp/odyssey-erp/internal/auth"
	boardpackhttp "github.com/odyssey-erp/odyssey-erp/internal/boardpack/http"
	closehttp "github.com/odyssey-erp/odyssey-erp/internal/close/http"
	cmmshttp "github.com/odyssey-erp/odyssey-erp/internal/cmms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	consolhttp "github.com/odyssey-erp/odyssey-erp/internal/consol/http"
	"github.com/odyssey-erp/odyssey-erp/internal/crm"
	"github.com/odyssey-erp/odyssey-erp/internal/dashboard"
	"github.com/odyssey-erp/odyssey-erp/internal/delivery"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	documentshttp "github.com/odyssey-erp/odyssey-erp/internal/documents/http"
	eliminationhttp "github.com/odyssey-erp/odyssey-erp/internal/elimination/http"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/received"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/reversals"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/freight"
	hrattendance "github.com/odyssey-erp/odyssey-erp/internal/hr/attendance"
	hrchecklists "github.com/odyssey-erp/odyssey-erp/internal/hr/checklists"
	hremployees "github.com/odyssey-erp/odyssey-erp/internal/hr/employees"
	hrexpenses "github.com/odyssey-erp/odyssey-erp/internal/hr/expenses"
	hrleave "github.com/odyssey-erp/odyssey-erp/internal/hr/leave"
	hrovertime "github.com/odyssey-erp/odyssey-erp/internal/hr/overtime"
	hrperformance "github.com/odyssey-erp/odyssey-erp/internal/hr/performance"
	hrprofilechanges "github.com/odyssey-erp/odyssey-erp/internal/hr/profilechanges"
	hrreports "github.com/odyssey-erp/odyssey-erp/internal/hr/reports"
	hrschedule "github.com/odyssey-erp/odyssey-erp/internal/hr/schedule"
	insightshhtp "github.com/odyssey-erp/odyssey-erp/internal/insights/http"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/observability"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/portal"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/projects"
	qmshttp "github.com/odyssey-erp/odyssey-erp/internal/qms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/roles"
	"github.com/odyssey-erp/odyssey-erp/internal/sales"
	"github.com/odyssey-erp/odyssey-erp/internal/search"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
	"github.com/odyssey-erp/odyssey-erp/internal/users"
	"github.com/odyssey-erp/odyssey-erp/internal/variance"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/internal/wms"
	"github.com/odyssey-erp/odyssey-erp/jobs"
	"github.com/odyssey-erp/odyssey-erp/report"
	"github.com/odyssey-erp/odyssey-erp/web"
)

// RouterParams groups dependencies for building the HTTP router.
type RouterParams struct {
	Logger             *slog.Logger
	Config             *Config
	Templates          *view.Engine
	SessionManager     *shared.SessionManager
	SingleSignOn       SingleSignOn
	CSRFManager        *shared.CSRFManager
	AuthHandler        *auth.Handler
	AccountingHandler  *accounting.Handler
	ARHandler          *ar.Handler
	RolesHandler       *roles.Handler
	AccessHandler      *access.Handler
	UsersHandler       *users.Handler
	CloseHandler       *closehttp.Handler
	RatesHandler       *rates.Handler
	RevaluationHandler *revaluation.Handler
	EliminationHandler *eliminationhttp.Handler
	VarianceHandler    *variance.Handler
	InsightsHandler    *insightshhtp.Handler
	AuditHandler       *audithttp.Handler
	InventoryHandler   *inventory.Handler
	ProcurementHandler *procurement.Handler
	SalesHandler       *sales.Handler
	MasterDataHandler  *masterdata.Handler
	APHandler          *ap.Handler
	Pool               *pgxpool.Pool
	RBACMiddleware     rbac.Middleware

	ReportHandler          *report.Handler
	BoardPackHandler       *boardpackhttp.Handler
	JobHandler             *jobs.Handler
	AnalyticsHandler       *analytichttp.Handler
	ConsolHandler          *consolhttp.Handler
	PermissionsHandler     *rbac.PermissionsHandler
	Metrics                *observability.Metrics
	DashboardHandler       *dashboard.Handler
	SearchHandler          *search.Handler
	BankingHandler         *banking.Handler
	ReversalsHandler       *reversals.Handler
	CreditsHandler         *credits.Handler
	ReceivedHandler        *received.Handler
	BankFeedsHandler       *bankfeeds.Handler
	ForecastingHandler     *forecasting.Handler
	TreasuryHandler        *treasury.Handler
	InventoryService       *inventory.Service
	NotificationHandler    *notifications.Handler
	NotificationDispatcher *notifications.Dispatcher
	ApprovalsHandler       *approvals.Handler
	SignIn                 *signin.Checker
	HREmployeesHandler     *hremployees.Handler
	HRLeaveHandler         *hrleave.Handler
	HRAttendanceHandler    *hrattendance.Handler
	HRScheduleHandler      *hrschedule.Handler
	HROvertimeHandler      *hrovertime.Handler
	HRExpensesHandler      *hrexpenses.Handler
	HRProfileChangeHandler *hrprofilechanges.Handler
	HRChecklistsHandler    *hrchecklists.Handler
	HRPerformanceHandler   *hrperformance.Handler
	HRReportsHandler       *hrreports.Handler
	PayrollHandler         *payroll.Handler
	TaxHandler             *tax.Handler
	CRMHandler             *crm.Handler
	WMSHandler             *wms.Handler
	APIHandler             *apihttp.Handler
	APIPages               *apihttp.Pages
	PortalHandler          *portal.Handler
	POSHandler             *pos.Handler
	ProjectsHandler        *projects.Handler
	MRPHandler             *mrp.Handler
	DocumentsHandler       *documentshttp.Handler
	CMMSHandler            *cmmshttp.Handler
	QMSHandler             *qmshttp.Handler
	ConnectorsHandler      *connectors.WebhookHandler
	ConnectorsAdminHandler *connectors.AdminHandler
	LogisticsService       *logistics.Service
	DistributionHandler    *distribution.Handler
	TransferHandler        *distribution.TransferHandler
	FreightService         freight.Service
}

// releaseProfileWorkspaceFields returns the release profile members of the
// /api/me response. blockedPathPrefixes is present only when the profile has
// any, so the shell can hide links the profile boundary answers with 404.
func releaseProfileWorkspaceFields(name string, profile ReleaseProfile) map[string]any {
	fields := map[string]any{
		"releaseProfile":      name,
		"allowedPathPrefixes": profile.AllowedPathPrefixes(),
		"allowedExactPaths":   profile.AllowedExactPaths(),
	}
	if blocked := profile.BlockedPathPrefixes(); len(blocked) > 0 {
		fields["blockedPathPrefixes"] = blocked
	}
	return fields
}

type workspaceUser struct {
	ID            int64     `json:"id"`
	Email         string    `json:"email"`
	Name          string    `json:"name"`
	IsActive      bool      `json:"isActive"`
	CreatedAt     time.Time `json:"createdAt"`
	Theme         string    `json:"theme"`
	Language      string    `json:"language"`
	Notifications bool      `json:"notifications"`
}

type workspaceCompany struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func loadWorkspaceUser(ctx context.Context, pool *pgxpool.Pool, id int64) (workspaceUser, error) {
	var user workspaceUser
	err := pool.QueryRow(ctx, `SELECT id, email, name, is_active, created_at, ui_theme, ui_language, ui_notifications
		FROM users WHERE id = $1`, id).Scan(
		&user.ID, &user.Email, &user.Name, &user.IsActive, &user.CreatedAt,
		&user.Theme, &user.Language, &user.Notifications,
	)
	if user.Language == "" || user.Language == "bilingual" {
		user.Language = "id"
	}
	return user, err
}

// activeCompanyMiddleware keeps the session's company inside the companies
// the user may work in (see workspace.go). It re-evaluates on every request,
// so an expired or revoked assignment takes effect on an already-issued
// session: a company that is no longer permitted is replaced by the first
// permitted one, or cleared when there is none (fail closed; there is no
// implicit lowest-id company). A lookup error fails the request with 500
// and leaves the session company untouched: clearing it would make the next
// request fall back to the first permitted company, a silent company switch.
func activeCompanyMiddleware(pool *pgxpool.Pool, logger *slog.Logger, globalRoles []string) func(http.Handler) http.Handler {
	if pool == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return activeCompanyScope(pool, logger, globalRoles)
}

// activeCompanyScope is activeCompanyMiddleware over any sqlc.DBTX, so the
// unit tests can drive it with pgxmock.
func activeCompanyScope(db sqlc.DBTX, logger *slog.Logger, globalRoles []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess := shared.SessionFromContext(r.Context())
			if sess == nil || sess.User() == "" || r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
				next.ServeHTTP(w, r)
				return
			}
			userID, err := strconv.ParseInt(sess.User(), 10, 64)
			if err != nil {
				sess.Delete("company_id")
				next.ServeHTTP(w, r)
				return
			}
			current, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
			resolved, err := resolveWorkspaceCompany(r.Context(), db, userID, current, globalRoles)
			if err != nil {
				if logger != nil {
					logger.Error("resolve active company", slog.Int64("user_id", userID), slog.Any("error", err))
				}
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
			switch {
			case resolved == 0:
				if sess.Get("company_id") != "" {
					sess.Delete("company_id")
				}
			case resolved != current || sess.Get("company_id") != strconv.FormatInt(resolved, 10):
				sess.Set("company_id", strconv.FormatInt(resolved, 10))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireActiveCompany refuses company-scoped routes with 403 when the
// signed-in user has no active company. Several of those modules treat
// company 0 as "every company" in SQL ("$1 = 0 OR ..."); this guard keeps
// that value reachable by internal callers only. Anonymous requests pass
// through to the routes' own authentication and RBAC checks.
func requireActiveCompany(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess != nil && sess.User() != "" {
			if companyID, err := strconv.ParseInt(sess.Get("company_id"), 10, 64); err != nil || companyID <= 0 {
				shared.WriteHTTPError(w, http.StatusForbidden, "")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func redirectBackToWorkspace(w http.ResponseWriter, r *http.Request) {
	target := "/"
	if referer, err := url.Parse(r.Referer()); err == nil && referer.Path != "" && (referer.Host == "" || referer.Host == r.Host) {
		target = referer.RequestURI()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// listBehind returns the page to show after the company was changed: the one
// the user came from without its filters, or the list in front of the record it
// showed, because the other company does not have that.
func listBehind(routes chi.Routes, referer, host string) string {
	from, err := url.Parse(referer)
	if err != nil || !strings.HasPrefix(from.Path, "/") || (from.Host != "" && from.Host != host) {
		return "/"
	}
	path := from.Path
	for path != "/" && path != "" {
		match := chi.NewRouteContext()
		if routes.Match(match, http.MethodGet, path) && !strings.Contains(match.RoutePattern(), "{") {
			return path
		}
		path = path[:strings.LastIndex(path, "/")]
	}
	return "/"
}

// NewRouter constructs the chi.Router with Odyssey defaults.
func NewRouter(params RouterParams) http.Handler {
	r := chi.NewRouter()
	routes := chi.Routes(r) // groups below have an r of their own

	var globalRoles []string
	releaseProfile := ""
	if params.Config != nil {
		globalRoles = params.Config.GlobalRoleNames()
		if profile, err := ParseReleaseProfile(params.Config.ReleaseProfile); err == nil {
			releaseProfile = string(profile)
		}
	}

	if params.Config != nil {
		// Apply the release boundary before session, company, and auth work so
		// unsupported preview routes cannot trigger any downstream side effects.
		r.Use(ReleaseProfileMiddleware(params.Config.ReleaseProfile))
	}

	for _, mw := range MiddlewareStack(MiddlewareConfig{
		Logger:         params.Logger,
		Config:         params.Config,
		SessionManager: params.SessionManager,
		CSRFManager:    params.CSRFManager,
		Metrics:        params.Metrics,
	}) {
		r.Use(mw)
	}

	r.Use(chimw.Logger)
	r.Use(refuseUnreadable)
	r.Use(arrive(params.SessionManager))
	r.Use(activeUserMiddleware(poolUserActiveLookup(params.Pool), params.SingleSignOn, params.SessionManager, params.Logger))
	r.Use(requireSignIn)
	r.Use(activeCompanyMiddleware(params.Pool, params.Logger, globalRoles))
	if params.Pool != nil {
		r.Use(recordAccess(params.Pool, r, params.Logger, params.offerOtherCompany(globalRoles)))
		r.Use(keepEdits(params.Pool, r, params.Logger))
	}
	// All profiles but v0.10-core check route permissions in the active
	// company (rbac.ScopedRoute, rbac_user_role_assignments).
	// v0.10-core keeps the rc.11 contract: permissions come only from
	// user_roles; assignments only control which companies a user may select.
	// The release profile boundary itself is applied above, before the
	// session stack.
	coreScoped := false
	// v0.11-finance also asks for a right to look at a module before any other
	// of it. full leaves that to the routes, which all name their rights.
	viewFirst := false
	if params.Config != nil {
		if profile, err := ParseReleaseProfile(params.Config.ReleaseProfile); err == nil {
			coreScoped, viewFirst = profile.RequiresScopedAccess(), profile == ReleaseProfileV011Finance
		}
	}
	r.Use(menuViewer(params.RBACMiddleware, coreScoped, params.Logger))
	useCoreScope := func(router chi.Router, permissions ...string) {
		if coreScoped && !viewFirst {
			router.Use(rbac.ScopedRoute)
			return
		}
		applyScopedPermissions(router, coreScoped, params.RBACMiddleware, permissions...)
	}

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if params.Pool != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := params.Pool.Ping(ctx); err != nil {
				if params.Logger != nil {
					params.Logger.Error("health check postgres", slog.Any("error", err))
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"unavailable"}`))
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// Landing page for unauthenticated users
	r.Get("/welcome", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		csrfToken, _ := params.CSRFManager.EnsureToken(r.Context(), sess)
		var flash *shared.FlashMessage
		if sess != nil {
			flash = sess.PopFlash()
		}
		data := view.TemplateData{
			Title:     "Odyssey ERP",
			CSRFToken: csrfToken,
			Flash:     flash,
		}
		if err := params.Templates.Render(w, "pages/landing.html", data); err != nil {
			params.Logger.Error("render landing", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
	})

	// Public legal and compliance documents
	renderLegal := func(w http.ResponseWriter, r *http.Request, topic, title, currentPath string) {
		sess := shared.SessionFromContext(r.Context())
		csrfToken, _ := params.CSRFManager.EnsureToken(r.Context(), sess)
		var flash *shared.FlashMessage
		if sess != nil {
			flash = sess.PopFlash()
		}
		data := view.TemplateData{
			Title:       title,
			CSRFToken:   csrfToken,
			Flash:       flash,
			CurrentPath: currentPath,
			Data: map[string]any{
				"Topic":         topic,
				"EffectiveDate": "1 Januari 2026",
				"Version":       "2026.2",
			},
		}
		if err := params.Templates.Render(w, "pages/legal.html", data); err != nil {
			params.Logger.Error("render legal", slog.String("topic", topic), slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
	}

	r.Route("/legal", func(r chi.Router) {
		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/legal/privacy", http.StatusMovedPermanently)
		})
		r.Get("/privacy", func(w http.ResponseWriter, r *http.Request) {
			renderLegal(w, r, "privacy", "Kebijakan Privasi · Odyssey ERP", "/legal/privacy")
		})
		r.Get("/terms", func(w http.ResponseWriter, r *http.Request) {
			renderLegal(w, r, "terms", "Syarat & Ketentuan Layanan · Odyssey ERP", "/legal/terms")
		})
		r.Get("/security", func(w http.ResponseWriter, r *http.Request) {
			renderLegal(w, r, "security", "Pernyataan Keamanan Sistem · Odyssey ERP", "/legal/security")
		})
	})

	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())

		// Redirect to landing page if not authenticated
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/welcome", http.StatusSeeOther)
			return
		}
		if params.PortalHandler != nil {
			if only, err := params.PortalHandler.OnlyHere(r); err != nil {
				params.Logger.Error("look for the portal of a user", slog.Any("error", err))
			} else if only {
				http.Redirect(w, r, "/portal/app", http.StatusSeeOther)
				return
			}
		}

		csrfToken, _ := params.CSRFManager.EnsureToken(r.Context(), sess)
		var flash *shared.FlashMessage
		if sess != nil {
			flash = sess.PopFlash()
		}
		appEnv := ""
		if params.Config != nil {
			appEnv = params.Config.AppEnv
		}
		data := view.TemplateData{
			Title:     "Odyssey ERP",
			CSRFToken: csrfToken,
			Flash:     flash,
			Data: map[string]any{
				"AppEnv":            appEnv,
				"NoCompanyAssigned": params.Pool != nil && sess.Get("company_id") == "",
			},
		}
		if err := params.Templates.Render(w, "pages/home.html", data); err != nil {
			params.Logger.Error("render home", slog.Any("error", err))
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
	})

	if params.AuthHandler != nil {
		r.Route("/auth", params.AuthHandler.MountRoutes)
	}
	// Personal workspace pages and preferences.
	r.Get("/profile", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		id, err := strconv.ParseInt(sess.User(), 10, 64)
		if err != nil || params.Pool == nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		user, err := loadWorkspaceUser(r.Context(), params.Pool, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			return
		}
		csrfToken, _ := params.CSRFManager.EnsureToken(r.Context(), sess)
		_ = params.Templates.Render(w, "pages/profile.html", view.TemplateData{Title: "Profil", CSRFToken: csrfToken, Flash: sess.PopFlash(), Data: map[string]any{"User": user}})
	})
	r.Post("/profile", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		id, err := strconv.ParseInt(sess.User(), 10, 64)
		name := strings.TrimSpace(r.PostFormValue("name"))
		if err != nil || name == "" || params.Pool == nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Nama wajib diisi"})
			http.Redirect(w, r, "/profile", http.StatusSeeOther)
			return
		}
		if _, err = params.Pool.Exec(r.Context(), "UPDATE users SET name = $1, updated_at = NOW() WHERE id = $2", name, id); err != nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Profil tidak dapat diperbarui"})
		} else {
			sess.Set("user.name", name)
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Profil berhasil diperbarui"})
		}
		http.Redirect(w, r, "/profile", http.StatusSeeOther)
	})
	r.Get("/settings", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		id, err := strconv.ParseInt(sess.User(), 10, 64)
		if err != nil || params.Pool == nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		user, err := loadWorkspaceUser(r.Context(), params.Pool, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			return
		}
		csrfToken, _ := params.CSRFManager.EnsureToken(r.Context(), sess)
		_ = params.Templates.Render(w, "pages/settings.html", view.TemplateData{Title: "Pengaturan", CSRFToken: csrfToken, Flash: sess.PopFlash(), Data: map[string]any{"User": user, "ChoosePassword": r.Context().Value(choosePasswordKey{}) != nil}})
	})

	if params.ConnectorsAdminHandler != nil {
		r.With(requireActiveCompany, params.scoped).Route("/settings/integrations", params.ConnectorsAdminHandler.MountSettingsRoutes)
	}

	// Module pages that are only a template.
	params.modulePage(r, "/pos/terminal", "pages/pos/terminal.html", "POS Terminal", shared.PermPOSView, shared.PermPOSSell, shared.PermPOSManage)
	// What the workspace promised is in the library.
	r.With(requireActiveCompany, params.scoped, params.RBACMiddleware.RequireAny(shared.PermDocumentsView)).Get("/documents/workspace", http.RedirectHandler("/documents/library", http.StatusSeeOther).ServeHTTP)

	r.Post("/settings", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		isJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
		theme := r.PostFormValue("theme")
		if theme != "light" && theme != "dark" {
			theme = "system"
		}
		id, err := strconv.ParseInt(sess.User(), 10, 64)
		if err != nil || params.Pool == nil {
			if isJSON {
				http.Error(w, "invalid user", http.StatusBadRequest)
				return
			}
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Pengaturan tidak dapat disimpan"})
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		if isJSON && r.PostFormValue("language") == "" {
			_, _ = params.Pool.Exec(r.Context(), "UPDATE users SET ui_theme = $1, updated_at = NOW() WHERE id = $2", theme, id)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		language := r.PostFormValue("language")
		if language != "id" && language != "en" {
			language = "id"
		}
		notifications := r.PostFormValue("notifications") == "enabled"
		if _, err = params.Pool.Exec(r.Context(), "UPDATE users SET ui_theme = $1, ui_language = $2, ui_notifications = $3, updated_at = NOW() WHERE id = $4", theme, language, notifications, id); err != nil {
			if isJSON {
				http.Error(w, "update failed", http.StatusInternalServerError)
				return
			}
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Pengaturan tidak dapat disimpan"})
		} else {
			if isJSON {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Pengaturan berhasil disimpan"})
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
	})
	r.Post("/settings/security/password", params.changePassword)
	r.Post("/company/select", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		userID, userErr := strconv.ParseInt(sess.User(), 10, 64)
		companyID, err := strconv.ParseInt(r.PostFormValue("company_id"), 10, 64)
		if userErr != nil || err != nil || companyID <= 0 || params.Pool == nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Perusahaan tidak valid"})
			redirectBackToWorkspace(w, r)
			return
		}
		// Only a company the user may work in can be selected; any other id,
		// existing or not, gets the same answer.
		permitted, err := workspaceCompanyPermitted(r.Context(), params.Pool, userID, companyID, globalRoles)
		if err != nil && params.Logger != nil {
			params.Logger.Error("check selected company", slog.Int64("user_id", userID), slog.Any("error", err))
		}
		if err != nil || !permitted {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Perusahaan tidak ditemukan"})
			redirectBackToWorkspace(w, r)
			return
		}
		sess.Set("company_id", strconv.FormatInt(companyID, 10))
		// A branch belongs to its company. Clear a previous branch selection so
		// a company switch cannot retain a stale cross-tenant scope.
		sess.Set("branch_id", "")
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Perusahaan aktif diperbarui"})
		next := listBehind(routes, r.Referer(), r.Host)
		if back := r.PostFormValue("open"); shared.OwnPage(back) { // a record of that company, see offerOtherCompany
			next = back
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
	})
	r.Post("/branch/select", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		userID, userErr := strconv.ParseInt(sess.User(), 10, 64)
		companyID, companyErr := strconv.ParseInt(sess.Get("company_id"), 10, 64)
		branchID, branchErr := strconv.ParseInt(r.PostFormValue("branch_id"), 10, 64)
		if userErr != nil || companyErr != nil || branchErr != nil || companyID <= 0 || branchID <= 0 || params.Pool == nil {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Cabang tidak valid"})
			redirectBackToWorkspace(w, r)
			return
		}
		allowed, err := workspaceBranchPermitted(r.Context(), params.Pool, userID, companyID, branchID, globalRoles)
		if err != nil && params.Logger != nil {
			params.Logger.Error("check selected branch", slog.Int64("user_id", userID), slog.Any("error", err))
		}
		if err != nil || !allowed {
			sess.AddFlash(shared.FlashMessage{Kind: "error", Message: "Cabang tidak ditemukan"})
			redirectBackToWorkspace(w, r)
			return
		}
		sess.Set("branch_id", strconv.FormatInt(branchID, 10))
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: "Cabang aktif diperbarui"})
		redirectBackToWorkspace(w, r)
	})
	// Company-scoped route groups refuse a signed-in user without an active
	// company (requireActiveCompany) and, on v0.11-finance, read permissions in
	// that company. "/", "/auth/*", "/api/me",
	// "/company/select", "/settings" and "/healthz" stay reachable.
	// scopedGroup mounts routes that work without an active company in the
	// profiles that read roles globally.
	scopedGroup := func(mount func(chi.Router)) {
		r.Group(func(r chi.Router) {
			r.Use(params.scoped)
			mount(r)
		})
	}
	companyScoped := func(mount func(chi.Router)) func(chi.Router) {
		return func(r chi.Router) {
			r.Use(requireActiveCompany, params.scoped)
			mount(r)
		}
	}
	// guarded is companyScoped plus read and write permissions, for modules that
	// do not declare permissions per route.
	guarded := func(read, write []string, mount func(chi.Router)) func(chi.Router) {
		return companyScoped(func(r chi.Router) {
			r.Use(params.readWrite(read, write))
			mount(r)
		})
	}

	// Register freight routes
	r.Group(guarded([]string{shared.PermLogisticsFreightView}, []string{shared.PermLogisticsFreightManage}, freight.NewHandler(params.FreightService).RegisterRoutes))

	// Register Logistics UI form routes
	csrfForReq := func(r *http.Request) string {
		if params.CSRFManager != nil {
			t, _ := params.CSRFManager.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
			return t
		}
		return ""
	}

	// The company and user always come from the session: requireActiveCompany and
	// the permission check have already refused callers without them.
	identity := func(r *http.Request) shared.RequestIdentity {
		id, _ := shared.IdentityFromContext(r.Context())
		return id
	}
	logisticsRoute := func(permissions ...string) chi.Router {
		return r.With(requireActiveCompany, params.scoped, params.RBACMiddleware.RequireAny(permissions...))
	}

	logisticsRoute(shared.PermLogisticsFleetView, shared.PermLogisticsFleetManage).Get("/logistics/fleet", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID

		vehicles, _ := params.LogisticsService.ListVehicles(ctx, companyID)
		available, inUse, inMaintenance := 0, 0, 0
		for _, v := range vehicles {
			switch v.Status {
			case logistics.VehicleStatusAvailable:
				available++
			case logistics.VehicleStatusInUse:
				inUse++
			case logistics.VehicleStatusMaintenance:
				inMaintenance++
			}
		}
		_ = params.Templates.Render(w, "pages/logistics/fleet_management.html", view.TemplateData{
			Title:       "Fleet Management",
			CurrentPath: "/logistics/fleet",
			CSRFToken:   csrfForReq(r),
			Data: map[string]interface{}{
				"Vehicles":  vehicles,
				"Total":     len(vehicles),
				"Available": available,
				"InTransit": inUse,
				"InMaint":   inMaintenance,
			},
		})
	})
	logisticsRoute(shared.PermLogisticsFleetManage, shared.PermLogisticsFleetManage).Get("/logistics/fleet/new", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID
		fleets, _ := params.LogisticsService.ListFleets(ctx, companyID)
		_ = params.Templates.Render(w, "pages/logistics/new_vehicle.html", view.TemplateData{
			Title:       "Register Vehicle",
			CurrentPath: "/logistics/fleet",
			CSRFToken:   csrfForReq(r),
			Data:        map[string]interface{}{"Fleets": fleets},
		})
	})
	logisticsRoute(shared.PermLogisticsFleetManage, shared.PermLogisticsFleetManage).Post("/logistics/fleet/new", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID
		userID := identity(r).UserID
		_ = r.ParseForm()
		fleetID, _ := strconv.ParseInt(r.FormValue("fleet_id"), 10, 64)
		input := logistics.CreateVehicleInput{
			CompanyID:           companyID,
			FleetID:             fleetID,
			VehicleRegistration: r.FormValue("registration"),
			VehicleType:         logistics.VehicleType(r.FormValue("type")),
			LicensePlate:        r.FormValue("license_plate"),
			Make:                r.FormValue("make"),
			Model:               r.FormValue("model"),
			VIN:                 r.FormValue("vin"),
			CreatedBy:           userID,
		}
		if maxW := r.FormValue("max_weight"); maxW != "" {
			kg, err := shared.ParseAmount(maxW)
			if err != nil {
				http.Redirect(w, r, "/logistics/fleet/new?error=1", http.StatusSeeOther)
				return
			}
			input.MaxWeightKg = &kg
		}
		_, err := params.LogisticsService.RegisterVehicle(ctx, input)
		if err != nil {
			http.Redirect(w, r, "/logistics/fleet/new?error=1", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/logistics/fleet", http.StatusSeeOther)
	})

	logisticsRoute(shared.PermLogisticsPlanView, shared.PermLogisticsPlanManage).Get("/logistics/trips", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID

		trips, _ := params.LogisticsService.ListActiveTrips(ctx, companyID)
		_ = params.Templates.Render(w, "pages/logistics/trip_management.html", view.TemplateData{
			Title:       "Trip Management",
			CurrentPath: "/logistics/trips",
			CSRFToken:   csrfForReq(r),
			Data:        map[string]interface{}{"Trips": trips},
		})
	})
	logisticsRoute(shared.PermLogisticsPlanManage, shared.PermLogisticsPlanManage).Get("/logistics/trips/new", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID
		vehicles, _ := params.LogisticsService.ListAvailableVehicles(ctx, companyID)
		drivers, _ := params.LogisticsService.ListAvailableDrivers(ctx, companyID)
		_ = params.Templates.Render(w, "pages/logistics/new_trip.html", view.TemplateData{
			Title:       "Plan New Trip",
			CurrentPath: "/logistics/trips",
			CSRFToken:   csrfForReq(r),
			Data:        map[string]interface{}{"Vehicles": vehicles, "Drivers": drivers},
		})
	})
	logisticsRoute(shared.PermLogisticsPlanManage, shared.PermLogisticsPlanManage).Post("/logistics/trips/new", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID
		userID := identity(r).UserID
		_ = r.ParseForm()
		vehicleID, _ := strconv.ParseInt(r.FormValue("vehicle_id"), 10, 64)
		driverID, _ := strconv.ParseInt(r.FormValue("driver_id"), 10, 64)
		input := logistics.CreateTripInput{
			CompanyID:  companyID,
			TripNumber: r.FormValue("trip_number"),
			VehicleID:  vehicleID,
			DriverID:   driverID,
			CreatedBy:  userID,
		}
		if startStr := r.FormValue("planned_start"); startStr != "" {
			if t, err := time.Parse("2006-01-02T15:04", startStr); err == nil {
				input.PlannedStartAt = &t
			}
		}
		_, err := params.LogisticsService.PlanTrip(ctx, input)
		if err != nil {
			http.Redirect(w, r, "/logistics/trips/new?error=1", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/logistics/trips", http.StatusSeeOther)
	})

	logisticsRoute(shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage).Get("/logistics/rate-cards", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID

		filter := freight.RateCardFilter{} // fetch all
		rateCards, _ := params.FreightService.ListRateCards(ctx, companyID, filter)
		_ = params.Templates.Render(w, "pages/logistics/rate_cards.html", view.TemplateData{
			Title:       "Rate Cards",
			CurrentPath: "/logistics/rate-cards",
			CSRFToken:   csrfForReq(r),
			Data:        map[string]interface{}{"RateCards": rateCards},
		})
	})

	logisticsRoute(shared.PermLogisticsFreightManage).Get("/logistics/rate-cards/new", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		params.renderRateCardForm(w, r, csrfForReq(r), "", http.StatusOK)
	})
	logisticsRoute(shared.PermLogisticsFreightManage).Post("/logistics/rate-cards/new", func(w http.ResponseWriter, r *http.Request) {
		params.createRateCard(w, r, identity(r), csrfForReq(r))
	})

	logisticsRoute(shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage).Get("/logistics/freight", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		companyID := identity(r).CompanyID

		filter := freight.FreightChargeFilter{}
		charges, _ := params.FreightService.ListFreightCharges(ctx, companyID, filter)
		_ = params.Templates.Render(w, "pages/logistics/freight_charges.html", view.TemplateData{
			Title:       "Freight Charges",
			CurrentPath: "/logistics/freight",
			CSRFToken:   csrfForReq(r),
			Data:        map[string]interface{}{"FreightCharges": charges},
		})
	})

	logisticsRoute(shared.PermLogisticsFreightManage, shared.PermLogisticsFreightManage).Post("/logistics/freight/{id}/invoice", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		ident := identity(r)
		chargeIDStr := chi.URLParam(r, "id")
		chargeID, _ := strconv.ParseInt(chargeIDStr, 10, 64)

		_, err := params.FreightService.MarkFreightChargeInvoiced(ctx, ident.CompanyID, ident.UserID, chargeID)
		if err != nil {
			params.Logger.Error("failed to mark freight charge invoiced", "error", err)
			http.Redirect(w, r, "/logistics/freight?error=1", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/logistics/freight", http.StatusSeeOther)
	})

	r.Get("/api/me", func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		if sess == nil || sess.User() == "" {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		id, err := strconv.ParseInt(sess.User(), 10, 64)
		if err != nil || params.Pool == nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		user, err := loadWorkspaceUser(r.Context(), params.Pool, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			return
		}
		companies, err := loadWorkspaceCompanies(r.Context(), params.Pool, id, globalRoles)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		activeCompanyID, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
		profile := ReleaseProfileFull
		if params.Config != nil {
			if parsed, parseErr := ParseReleaseProfile(params.Config.ReleaseProfile); parseErr == nil {
				profile = parsed
			}
		}
		w.Header().Set("Content-Type", "application/json")
		payload := releaseProfileWorkspaceFields(releaseProfile, profile)
		payload["user"] = user
		payload["companies"] = companies
		payload["activeCompanyID"] = activeCompanyID
		_ = json.NewEncoder(w).Encode(payload)
	})
	if params.NotificationHandler != nil {
		params.NotificationHandler.MountRoutes(r)
	}
	if params.ApprovalsHandler != nil {
		// A policy may serve every company, like master data.
		r.With(params.masterDataScope(globalRoles), params.scoped).Route("/approvals", params.ApprovalsHandler.MountRoutes)
	}
	if params.HREmployeesHandler != nil {
		r.Route("/hr/employees", companyScoped(params.HREmployeesHandler.MountRoutes))
	}
	if params.HRLeaveHandler != nil {
		r.Route("/hr/leave", companyScoped(params.HRLeaveHandler.MountRoutes))
	}
	if params.HRAttendanceHandler != nil {
		r.Route("/hr/attendance", companyScoped(params.HRAttendanceHandler.MountRoutes))
	}
	if params.HRScheduleHandler != nil {
		r.Route("/hr/holidays", companyScoped(params.HRScheduleHandler.MountHolidayRoutes))
		r.Route("/hr/shifts", companyScoped(params.HRScheduleHandler.MountShiftRoutes))
	}
	if params.HROvertimeHandler != nil {
		r.Route("/hr/overtime", companyScoped(params.HROvertimeHandler.MountRoutes))
	}
	if params.HRExpensesHandler != nil {
		r.Route("/hr/expenses", companyScoped(params.HRExpensesHandler.MountRoutes))
	}
	if params.HRProfileChangeHandler != nil {
		r.Route("/hr/profile-changes", companyScoped(params.HRProfileChangeHandler.MountRoutes))
	}
	if params.HRChecklistsHandler != nil {
		r.Route("/hr/checklists", companyScoped(params.HRChecklistsHandler.MountRoutes))
	}
	if params.HRPerformanceHandler != nil {
		r.Route("/hr/performance", companyScoped(params.HRPerformanceHandler.MountRoutes))
	}
	if params.HRReportsHandler != nil {
		r.Group(companyScoped(params.HRReportsHandler.MountRoutes))
	}
	if params.PayrollHandler != nil {
		r.Route("/payroll", companyScoped(params.PayrollHandler.MountRoutes))
	}
	if params.TaxHandler != nil {
		r.Route("/tax", companyScoped(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles)) // all companies use the same rates and codes
			params.TaxHandler.MountRoutes(r)
		}))
	}
	if params.CRMHandler != nil {
		r.Route("/crm", companyScoped(params.CRMHandler.MountRoutes))
	}
	if params.AccountingHandler != nil {
		r.Route("/accounting", companyScoped(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles)) // the chart of accounts is master data
			useCoreScope(r, shared.PermFinanceGLView)
			r.Use(params.readWrite([]string{shared.PermFinanceGLView}, []string{shared.PermFinanceGLEdit}))
			params.AccountingHandler.MountRoutes(r)
		}))
	}
	if params.ARHandler != nil {
		r.Route("/finance/ar", companyScoped(func(r chi.Router) {
			useCoreScope(r, shared.PermFinanceARView)
			params.ARHandler.MountRoutes(r)
		}))
	}
	if params.APHandler != nil {
		r.Route("/finance/ap", companyScoped(func(r chi.Router) {
			useCoreScope(r, shared.PermFinanceAPView)
			params.APHandler.MountRoutes(r)
		}))
	}
	if params.RolesHandler != nil {
		r.Route("/roles", func(r chi.Router) {
			params.RolesHandler.MountRoutes(r)
		})
	}
	if params.UsersHandler != nil {
		scopedGroup(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles))
			r.Route("/users", params.UsersHandler.MountRoutes)
		})
	}
	if params.AccessHandler != nil {
		r.Route("/access", companyScoped(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles))
			params.AccessHandler.MountRoutes(r)
		}))
	}
	if params.RatesHandler != nil {
		r.Route("/accounting/exchange-rates", companyScoped(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles)) // all companies use the same rates
			r.Use(params.readWrite([]string{shared.PermFinanceGLView, shared.PermFinanceFXView, shared.PermFinanceFXOverride}, []string{shared.PermFinanceFXOverride}))
			params.RatesHandler.MountRoutes(r)
		}))
	}
	if params.RevaluationHandler != nil {
		r.Route("/accounting/revaluations", companyScoped(func(r chi.Router) {
			r.Use(params.readWrite([]string{shared.PermFinanceGLView, shared.PermFinanceFXView, shared.PermFinanceFXRevalue}, []string{shared.PermFinanceFXRevalue}))
			params.RevaluationHandler.MountRoutes(r)
		}))
	}
	if params.CloseHandler != nil {
		r.Group(companyScoped(params.CloseHandler.MountRoutes))
	}
	if params.BoardPackHandler != nil {
		r.Group(companyScoped(params.BoardPackHandler.MountRoutes))
	}
	if params.EliminationHandler != nil {
		r.Group(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles), params.inCompaniesWith(shared.PermFinanceConsolManage))
			params.EliminationHandler.MountRoutes(r)
		})
	}
	if params.VarianceHandler != nil {
		r.Group(companyScoped(params.VarianceHandler.MountRoutes))
	}
	if params.InventoryHandler != nil {
		r.Route("/inventory", companyScoped(func(r chi.Router) {
			useCoreScope(r, shared.PermInventoryView)
			params.InventoryHandler.MountRoutes(r)
		}))
	}
	if params.DistributionHandler != nil {
		r.Route("/distribution", companyScoped(func(r chi.Router) {
			r.Use(params.scoped)
			params.DistributionHandler.MountRoutes(r, params.RBACMiddleware.RequireAny)
			if params.TransferHandler != nil {
				r.Route("/transfers", params.TransferHandler.MountRoutes)
			}
		}))
	}
	if params.ProcurementHandler != nil {
		r.Route("/procurement", companyScoped(params.ProcurementHandler.MountRoutes))
	}
	if params.SalesHandler != nil {
		r.Route("/sales", companyScoped(func(r chi.Router) {
			useCoreScope(r, shared.PermCustomerView, shared.PermQuotationView, shared.PermSalesOrderView)
			params.SalesHandler.MountRoutes(r)
		}))
	}
	if params.MasterDataHandler != nil {
		r.Route("/masterdata", func(r chi.Router) {
			useCoreScope(r, shared.PermMasterView)
			r.Use(params.masterDataScope(globalRoles))
			params.MasterDataHandler.MountRoutes(r)
		})
	}
	if params.WMSHandler != nil {
		r.Route("/wms", companyScoped(params.WMSHandler.MountRoutes))
	}
	if params.APIPages != nil {
		r.Route(apihttp.PagePath, guarded([]string{shared.PermAPIManage}, []string{shared.PermAPIManage}, params.APIPages.MountRoutes))
	}
	if params.APIHandler != nil {
		params.APIHandler.MountRoutes(r)
	}
	if params.PortalHandler != nil {
		r.Group(func(r chi.Router) {
			r.Use(params.scoped)
			params.PortalHandler.MountRoutes(r)
		})
	}
	if params.POSHandler != nil {
		r.Route("/pos", companyScoped(params.POSHandler.MountRoutes))
	}
	if params.ProjectsHandler != nil {
		r.Route("/projects", companyScoped(params.ProjectsHandler.MountRoutes))
	}
	if params.MRPHandler != nil {
		r.Route("/mrp", companyScoped(params.MRPHandler.MountRoutes))
	}
	if params.DocumentsHandler != nil {
		r.Route("/documents", companyScoped(func(r chi.Router) {
			useCoreScope(r, shared.PermDocumentsView)
			params.DocumentsHandler.MountRoutes(r)
		}))
	}
	if params.CMMSHandler != nil {
		r.Route("/cmms", companyScoped(func(r chi.Router) {
			useCoreScope(r, cmmsViewPermissions...)
			r.With(params.RBACMiddleware.RequireAny(cmmsViewPermissions...)).
				Get("/dashboard", params.CMMSHandler.Overview())
			params.CMMSHandler.MountRoutes(r)
		}))
	}
	if params.QMSHandler != nil {
		r.Route("/qms", companyScoped(func(r chi.Router) {
			useCoreScope(r, qmsViewPermissions...)
			r.With(params.RBACMiddleware.RequireAny(qmsViewPermissions...)).
				Get("/dashboard", params.QMSHandler.Overview())
			params.QMSHandler.MountRoutes(r)
		}))
	}
	if params.ConnectorsHandler != nil {
		r.Route("/webhooks/connectors", params.ConnectorsHandler.MountRoutes)
		// Where a payment provider sends customers who have paid.
		r.Get("/pay/done", func(w http.ResponseWriter, r *http.Request) {
			if err := params.Templates.Render(w, "pages/payment_done.html", view.TemplateData{Title: "Terima kasih / Thank you", CurrentPath: "/pay/done"}); err != nil {
				params.Logger.Error("render payment page", slog.Any("error", err))
			}
		})
	}
	r.Route("/delivery", func(r chi.Router) {
		r.Use(requireActiveCompany)
		useCoreScope(r, shared.PermDeliveryOrderView)
		if params.InventoryService == nil {
			// Fail loudly instead of leaving /delivery as a silent 404. The
			// permission check keeps unauthenticated callers out.
			const msg = "delivery routes not mounted: InventoryService is nil"
			if params.Logger != nil {
				params.Logger.Error(msg)
			}
			r.With(params.RBACMiddleware.RequireAny(shared.PermDeliveryOrderView)).
				HandleFunc("/*", func(w http.ResponseWriter, _ *http.Request) {
					shared.WriteHTTPError(w, http.StatusServiceUnavailable, msg)
				})
			return
		}
		var lots *inventory.Repository
		if releaseProfile != "" && releaseProfile != string(ReleaseProfileV010Core) {
			lots = inventory.NewRepository(params.Pool)
		}
		delivery.MountRoutes(r, params.Pool, params.Logger, params.Templates, params.CSRFManager, params.RBACMiddleware, params.InventoryService, lots)
	})
	if params.ReportHandler != nil {
		r.With(requireActiveCompany, params.scoped, params.RBACMiddleware.RequireAny(shared.PermReportView)).Route("/report", func(r chi.Router) {
			params.ReportHandler.MountRoutes(r, params.RBACMiddleware.RequireAny)
		})
	}
	if params.ConsolHandler != nil {
		r.Group(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles), params.inCompaniesWith(shared.PermFinanceConsolView, shared.PermFinanceConsolExport, shared.PermFinanceConsolManage), params.consolidationGroup)
			params.ConsolHandler.MountRoutes(r)
		})
	}
	if params.BankingHandler != nil {
		r.Route("/finance/banking", guarded([]string{shared.PermFinanceGLView}, []string{shared.PermFinanceGLEdit}, params.BankingHandler.MountRoutes))
	}
	if params.ReceivedHandler != nil {
		r.Route(received.Path, companyScoped(params.ReceivedHandler.MountRoutes))
	}
	if params.CreditsHandler != nil {
		r.Group(companyScoped(params.CreditsHandler.MountRoutes))
	}
	if params.ReversalsHandler != nil {
		r.Group(companyScoped(params.ReversalsHandler.MountRoutes))
	}
	if params.BankFeedsHandler != nil {
		r.Route("/finance/bankfeeds", func(r chi.Router) {
			// Notices of a provider are checked by their signature; there is nobody who could have a right.
			r.Group(companyScoped(params.BankFeedsHandler.MountRoutes))
			r.Group(guarded([]string{shared.PermFinanceBankFeedManage}, []string{shared.PermFinanceBankFeedManage}, params.BankFeedsHandler.MountPages))
		})
	}
	if params.ForecastingHandler != nil {
		r.Route("/finance/forecasting", companyScoped(func(r chi.Router) {
			mountForecastingRoutes(r, params.ForecastingHandler, coreScoped, params.RBACMiddleware)
		}))
	}
	if params.TreasuryHandler != nil {
		r.Route("/finance/treasury", companyScoped(func(r chi.Router) {
			if !coreScoped {
				params.TreasuryHandler.MountScopedRoutes(r, params.RBACMiddleware.RequireAny)
				return
			}
			r.Use(rbac.ScopedRoute)
			params.TreasuryHandler.MountScopedRoutes(r, params.RBACMiddleware.RequireAnyInScope)
		}))
	}
	if params.JobHandler != nil {
		r.With(params.RBACMiddleware.RequireAny(shared.PermSystemOperationsView)).Route("/jobs", params.JobHandler.MountRoutes)
	}
	if params.AnalyticsHandler != nil {
		scopedGroup(params.AnalyticsHandler.MountRoutes)
	}
	if params.InsightsHandler != nil {
		scopedGroup(params.InsightsHandler.MountRoutes)
	}
	if params.AuditHandler != nil {
		scopedGroup(func(r chi.Router) {
			r.Use(params.masterDataScope(globalRoles)) // for the records of no company
			params.AuditHandler.MountRoutes(r)
		})
	}
	if params.PermissionsHandler != nil {
		r.With(params.masterDataScope(globalRoles)).Route("/permissions", params.PermissionsHandler.MountRoutes)
	}
	if params.Metrics != nil {
		r.With(params.RBACMiddleware.RequireAny(shared.PermSystemOperationsView)).Get("/metrics", params.Metrics.HTMLHandler().ServeHTTP)
		r.With(params.metricsAccess).Method(http.MethodGet, "/metrics/prometheus", params.Metrics.Handler())
	}
	if params.DashboardHandler != nil {
		r.Group(companyScoped(func(r chi.Router) {
			if coreScoped {
				r.Use(rbac.ScopedRoute)
			}
			params.DashboardHandler.MountRoutes(r)
		}))
	}
	if params.SearchHandler != nil {
		// Search results are company data: require an active company and, on
		// bounded profiles, mark the route scoped so Granted evaluates the
		// same in-scope permissions as the destination routes.
		r.Group(companyScoped(func(r chi.Router) {
			if coreScoped {
				r.Use(rbac.ScopedRoute)
			}
			params.SearchHandler.MountRoutes(r)
		}))
	}

	staticFS, err := fs.Sub(web.Static, "static")
	if err != nil {
		params.Logger.Error("create static sub filesystem", slog.Any("error", err))
	} else {
		// Static file server with Cache-Control headers
		// Note: Static files are served without rate limiting (no session/CSRF needed)
		fileServer := http.StripPrefix("/static/", http.FileServer(http.FS(staticFS)))
		r.Method(http.MethodGet, "/static/*", staticCacheHandler(fileServer))
		r.Method(http.MethodHead, "/static/*", staticCacheHandler(fileServer))
	}

	return r
}

// ScopesPermissions reports whether the named release profile
// checks route permissions in the active company/branch scope.
func ScopesPermissions(profileName string) bool {
	profile, err := ParseReleaseProfile(profileName)
	return err == nil && profile.RequiresScopedAccess()
}

// cmmsViewPermissions grants entry to the /cmms group and its dashboard.
var cmmsViewPermissions = []string{
	shared.PermCMMSAssetView,
	shared.PermCMMSPlanView,
	shared.PermCMMSWorkOrderView,
}

// qmsViewPermissions grants entry to the /qms group and its dashboard.
var qmsViewPermissions = []string{
	shared.PermQMSNCRView,
	shared.PermQMSCAPAView,
	shared.PermQMSAuditView,
	shared.PermQMSInspectionView,
	shared.PermQMSComplaintView,
	shared.PermQMSSupplierQualityView,
	shared.PermQMSHoldView,
	shared.PermQMSAdmin,
}

// moduleDashboardHandler renders a static module dashboard page with a CSRF
// token for the current session.
func moduleDashboardHandler(params RouterParams, template, title, path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := shared.SessionFromContext(r.Context())
		var csrfToken string
		if sess != nil && params.CSRFManager != nil {
			csrfToken, _ = params.CSRFManager.EnsureToken(r.Context(), sess)
		}
		_ = params.Templates.Render(w, template, view.TemplateData{Title: title, CSRFToken: csrfToken, CurrentPath: path})
	}
}

// applyScopedPermissions marks router as tenant-scoped and requires any of
// permissions in the active scope. It does nothing when scoped is false, so
// the module's own user_roles-based checks are the only ones that run.
func applyScopedPermissions(router chi.Router, scoped bool, middleware rbac.Middleware, permissions ...string) {
	if !scoped {
		return
	}
	router.Use(rbac.ScopedRoute)
	router.Use(middleware.RequireAnyInScope(permissions...))
}

// mountForecastingRoutes keeps read and trigger permissions separate. A
// forecast viewer may inspect an existing run, but starting a new snapshot is
// a stateful/expensive operation and requires the company-scoped manage grant.
// v0.11-finance checks the grant in the active company scope; the other
// profiles check the user's roles.
func mountForecastingRoutes(router chi.Router, handler *forecasting.Handler, coreScoped bool, middleware rbac.Middleware) {
	require := middleware.RequireAny
	if coreScoped {
		router.Use(rbac.ScopedRoute)
		require = middleware.RequireAnyInScope
	}
	router.With(require(shared.PermFinanceForecastView, shared.PermFinanceForecastManage)).Get("/runs/latest", handler.GetLatestRun)
	router.With(require(shared.PermFinanceForecastManage)).Post("/runs", handler.TriggerRun)
}

// staticCacheHandler wraps a file server with Cache-Control headers.
// Static assets (JS, CSS, fonts, images) are cached for 1 hour in browser.
func staticCacheHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set Cache-Control header for static assets
		// public: can be cached by browsers and CDNs
		// max-age=3600: cache for 1 hour (3600 seconds)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		next.ServeHTTP(w, r)
	})
}
