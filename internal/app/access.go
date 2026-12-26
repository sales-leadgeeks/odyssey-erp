package app

import (
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// publicPaths answer without a signed-in user. Everything else is refused by
// requireSignIn before it reaches a module, so a route that forgets its own
// check fails closed. Add a path only when it authenticates its caller some
// other way or holds nothing private.
var publicPaths = []string{
	"/", // redirects anonymous visitors to the landing page
	"/healthz",
	"/pay/done", // where customers arrive after paying
	"/welcome",
	"/portal/invitations/accept", // the invitation token is the credential
	"/metrics/prometheus",        // bearer token, see metricsAccess
}

var publicPrefixes = []string{
	"/auth/",
	"/legal/",
	"/static/",
	"/finance/bankfeeds/webhooks/", // provider signature
	"/webhooks/connectors/",        // provider signature
	"/api/v1/",                     // API key
	"/api/v2/",                     // API key
}

// isMachineRequest reports a call that authenticates a system instead of a
// browser session: a provider callback, or a public API call with a key. No
// browser attaches those credentials on its own, so CSRF does not apply.
func isMachineRequest(r *http.Request) bool {
	if isBankFeedWebhookPath(r.URL.Path) {
		return true
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/webhooks/connectors/"); ok && rest != "" {
		return true
	}
	// Creating the first key acts on the session, so it keeps the CSRF check.
	return r.Header.Get("X-API-Key") != "" && !strings.HasSuffix(r.URL.Path, "/keys/bootstrap") && (strings.HasPrefix(r.URL.Path, "/api/v1/") || strings.HasPrefix(r.URL.Path, "/api/v2/"))
}

func isPublicPath(path string) bool {
	if path == "/legal" {
		return true
	}
	for _, p := range publicPaths {
		if path == p {
			return true
		}
	}
	for _, p := range publicPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// isPageView reports a browser that opens a page, as opposed to a script.
func isPageView(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// requireSignIn refuses anonymous callers on every path that is not public. A
// browser page view goes to the sign-in form; a script gets 401, because it
// would follow the redirect and mistake the form for its answer.
func requireSignIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sess := shared.SessionFromContext(r.Context()); (sess != nil && sess.User() != "") || isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if isPageView(r) {
			http.Redirect(w, r, shared.SignInPage(r), http.StatusSeeOther)
			return
		}
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
	})
}

// scoped marks a route so its permissions are read in the active company, on
// the profiles that check them there. Every guard for company data below has
// to use it: without it, a role held in one company would open another.
func (p RouterParams) scoped(next http.Handler) http.Handler {
	if p.Config != nil && ScopesPermissions(p.Config.ReleaseProfile) {
		return rbac.ScopedRoute(next)
	}
	return next
}

// readWrite requires one of the read permissions to view and one of the write
// permissions to do anything else. It is for route groups whose module does
// not declare permissions per route.
func (p RouterParams) readWrite(read, write []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		reader := p.RBACMiddleware.RequireAny(append(append([]string{}, read...), write...)...)(next)
		writer := p.RBACMiddleware.RequireAny(write...)(next)
		return p.scoped(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				reader.ServeHTTP(w, r)
				return
			}
			writer.ServeHTTP(w, r)
		}))
	}
}

// metricsAccess admits a scraper presenting METRICS_TOKEN as a bearer token,
// or a signed-in user who may view operations pages. Without a configured
// token only the latter works.
func (p RouterParams) metricsAccess(next http.Handler) http.Handler {
	token := ""
	if p.Config != nil {
		token = strings.TrimSpace(p.Config.MetricsToken)
	}
	operators := p.RBACMiddleware.RequireAny(shared.PermSystemOperationsView)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token != "" && bearer && subtle.ConstantTimeCompare([]byte(given), []byte(token)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		operators.ServeHTTP(w, r)
	})
}

// modulePage serves a page that is only a template: the data comes from the
// module's own API.
func (p RouterParams) modulePage(r chi.Router, path, template, title string, permissions ...string) {
	r.With(requireActiveCompany, p.scoped, p.RBACMiddleware.RequireAny(permissions...)).Get(path, moduleDashboardHandler(p, template, title, path))
}

// masterDataScope says which companies and shared records a request may reach
// in the master data. Companies, and records that every company uses, change
// for all: that takes org.edit, or an installation with one company.
func (p RouterParams) masterDataScope(globalRoles []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return p.scoped(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scope, err := p.loadMasterDataScope(r, globalRoles)
			if err != nil {
				if p.Logger != nil {
					p.Logger.Error("master data scope", slog.Any("error", err))
				}
				shared.WriteHTTPError(w, http.StatusInternalServerError, "")
				return
			}
			next.ServeHTTP(w, r.WithContext(mdshared.WithScope(r.Context(), scope)))
		}))
	}
}

func (p RouterParams) loadMasterDataScope(r *http.Request, globalRoles []string) (mdshared.Scope, error) {
	var scope mdshared.Scope
	sess := shared.SessionFromContext(r.Context())
	if sess == nil || p.Pool == nil {
		return scope, nil // the route's own guard refuses it
	}
	scope.UserID, _ = strconv.ParseInt(sess.User(), 10, 64)
	scope.CompanyID, _ = strconv.ParseInt(sess.Get("company_id"), 10, 64)
	companies, err := loadWorkspaceCompanies(r.Context(), p.Pool, scope.UserID, globalRoles)
	if err != nil {
		return scope, err
	}
	for _, c := range companies {
		scope.Companies = append(scope.Companies, c.ID)
	}
	granted, err := p.RBACMiddleware.Granted(r)
	if err != nil && !errors.Is(err, rbac.ErrNoRequestUser) {
		return scope, err
	}
	if scope.Shared = slices.Contains(granted, shared.PermOrgEdit); !scope.Shared {
		err = p.Pool.QueryRow(r.Context(), `SELECT COUNT(*) <= 1 FROM companies`).Scan(&scope.Shared)
	}
	return scope, err
}

// inCompaniesWith leaves only the companies in which the user holds one of the permissions, for pages that show or
// change figures of several companies at once. It follows masterDataScope. Where a role counts in every company, as in
// v0.10-core, there is nothing to leave out.
func (p RouterParams) inCompaniesWith(permissions ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if p.Config == nil || !ScopesPermissions(p.Config.ReleaseProfile) {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scope := mdshared.ScopeFrom(r.Context())
			if scope.UserID == 0 {
				next.ServeHTTP(w, r) // the route's own guard refuses it
				return
			}
			companies, err := p.RBACMiddleware.CompaniesWith(r, scope.Companies, permissions...)
			if err != nil {
				if p.Logger != nil {
					p.Logger.Error("companies of a permission", slog.Any("error", err))
				}
				shared.WriteHTTPError(w, http.StatusInternalServerError, "")
				return
			}
			scope.Companies = companies
			next.ServeHTTP(w, r.WithContext(mdshared.WithScope(r.Context(), scope)))
		})
	}
}

// consolidationGroup refuses the figures of a group unless the user may see
// them in all of its companies and works in one of them now. Every consolidation
// page and export names the group in the query.
func (p RouterParams) consolidationGroup(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		group := r.URL.Query().Get("group")
		if group == "" || p.Pool == nil {
			next.ServeHTTP(w, r) // the page asks for one
			return
		}
		id, err := strconv.ParseInt(group, 10, 64)
		if err != nil {
			next.ServeHTTP(w, r) // the page explains
			return
		}
		scope := mdshared.ScopeFrom(r.Context())
		var open bool
		err = p.Pool.QueryRow(r.Context(), `SELECT COALESCE(BOOL_AND(company_id = ANY($2::bigint[])) AND BOOL_OR(company_id = $3), FALSE)
			FROM consol_members WHERE group_id = $1 AND enabled`, id, append([]int64{}, scope.Companies...), scope.CompanyID).Scan(&open)
		if err != nil {
			if p.Logger != nil {
				p.Logger.Error("check consolidation group", slog.Any("error", err))
			}
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		if !open {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		next.ServeHTTP(w, r)
	})
}
