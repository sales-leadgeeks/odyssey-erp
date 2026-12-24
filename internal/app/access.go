package app

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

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

// requireSignIn refuses anonymous callers on every path that is not public:
// a browser page view goes to the sign-in form, anything else gets 401.
func requireSignIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sess := shared.SessionFromContext(r.Context()); (sess != nil && sess.User() != "") || isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
	})
}

// readWrite requires one of the read permissions to view and one of the write
// permissions to do anything else. It is for route groups whose module does
// not declare permissions per route.
func (p RouterParams) readWrite(read, write []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		reader := p.RBACMiddleware.RequireAny(append(append([]string{}, read...), write...)...)(next)
		writer := p.RBACMiddleware.RequireAny(write...)(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				reader.ServeHTTP(w, r)
				return
			}
			writer.ServeHTTP(w, r)
		})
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
	r.With(requireActiveCompany, p.RBACMiddleware.RequireAny(permissions...)).Get(path, moduleDashboardHandler(p, template, title, path))
}
