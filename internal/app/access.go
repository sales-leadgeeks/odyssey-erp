package app

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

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

// requireSignIn refuses anonymous callers on every path that is not public. A
// browser page view goes to the sign-in form; a script gets 401, because it
// would follow the redirect and mistake the form for its answer.
func requireSignIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sess := shared.SessionFromContext(r.Context()); (sess != nil && sess.User() != "") || isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
	})
}

// scoped marks a route so its permissions are read in the active company, on
// the profiles that check them there. Every guard for company data below has
// to use it: without it, a role held in one company would open another.
func (p RouterParams) scoped(next http.Handler) http.Handler {
	if p.Config != nil && releaseProfileScopesPermissions(p.Config.ReleaseProfile) {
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
