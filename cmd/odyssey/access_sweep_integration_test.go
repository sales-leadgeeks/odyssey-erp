//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var releaseProfiles = []string{"v0.10-core", "v0.11-finance", "full"}

// sweepClient drives the composed application in process. Every request comes
// from its own address, so the per-address rate limits stay out of the way.
type sweepClient struct {
	handler http.Handler
	cookie  *http.Cookie
	csrf    string
	peer    *int
}

func (c *sweepClient) do(method, path string, form url.Values, header http.Header) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	var body io.Reader
	if method != http.MethodGet && method != http.MethodHead {
		form.Set(shared.CSRFFormField, c.csrf)
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	for k, v := range header {
		r.Header[k] = v
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-CSRF-Token", c.csrf)
	}
	*c.peer++
	r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:4000", *c.peer>>16&255, *c.peer>>8&255, *c.peer&255)
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, r)
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "odyssey_session" && ck.Value != "" {
			c.cookie = ck
		}
	}
	return w
}

var csrfInput = regexp.MustCompile(`name="csrf_token"[^>]*value="([^"]+)"`)

// open starts a session the way a browser does and keeps its CSRF token.
func (c *sweepClient) open(t *testing.T) {
	t.Helper()
	w := c.do(http.MethodGet, "/auth/login", nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	m := csrfInput.FindStringSubmatch(w.Body.String())
	require.NotNil(t, m, "login page carries a CSRF token")
	c.csrf = m[1]
}

// sendJSON makes the kind of request a page script makes.
func (c *sweepClient) sendJSON(method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", c.csrf)
	*c.peer++
	r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:4000", *c.peer>>16&255, *c.peer>>8&255, *c.peer&255)
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, r)
	return w
}

func (c *sweepClient) login(t *testing.T, email, password string) {
	t.Helper()
	c.open(t)
	w := c.do(http.MethodPost, "/auth/login", url.Values{"email": {email}, "password": {password}}, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	require.NotContains(t, w.Header().Get("Location"), "/auth/login")
	w = c.do(http.MethodGet, "/profile", nil, nil)
	require.Equal(t, http.StatusOK, w.Code, "signed in")
	m := csrfInput.FindStringSubmatch(w.Body.String())
	require.NotNil(t, m)
	c.csrf = m[1]
}

// newSweepApp composes the shipped application for one profile over the
// suite's database clone and a private Redis.
func newSweepApp(t *testing.T, profile string) http.Handler {
	t.Helper()
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	redis := miniredis.RunT(t)
	for k, v := range map[string]string{
		"APP_ENV": "development", "RELEASE_PROFILE": profile, "REDIS_ADDR": redis.Addr(),
		"SESSION_SECRET": strings.Repeat("s", 32), "CSRF_SECRET": strings.Repeat("c", 32),
		"APP_MASTER_KEY":          base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))),
		"DOCUMENT_STORAGE_DRIVER": "local", "DOCUMENT_STORAGE_DIR": t.TempDir(), "BOARD_PACK_STORAGE": t.TempDir(),
		"SMTP_HOST": "127.0.0.1", "SMTP_PORT": "1",
	} {
		t.Setenv(k, v)
	}
	cfg, err := app.LoadConfig()
	require.NoError(t, err)
	// The router migrations are applied by the integration runner.
	router, cleanup, err := buildRouter(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	t.Cleanup(cleanup)
	return router
}

// createSweepUser adds an active user of company 1 whose only role holds no
// permission.
func createSweepUser(t *testing.T, password string) string {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer pool.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	email := fmt.Sprintf("no-permission-%d@example.test", time.Now().UnixNano())
	var userID, roleID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO users(email,password_hash,name,is_active) VALUES($1,$2,'No permission',TRUE) RETURNING id`, email, string(hash)).Scan(&userID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO roles(name,description) VALUES($1,'holds nothing') RETURNING id`, "empty-"+email).Scan(&roleID))
	_, err = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, userID, roleID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT MIN(id),$1,$2 FROM companies`, userID, roleID)
	require.NoError(t, err)
	return email
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

func sweepRoutes(t *testing.T, router http.Handler, profile string) []app.RouteEntry {
	t.Helper()
	parsed, err := app.ParseReleaseProfile(profile)
	require.NoError(t, err)
	all, err := app.WalkRoutes(router)
	require.NoError(t, err)
	var routes []app.RouteEntry
	for _, e := range all {
		switch e.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if parsed.AllowsPath(pathParam.ReplaceAllString(e.Pattern, "1")) {
				routes = append(routes, e)
			}
		}
	}
	require.NotEmpty(t, routes)
	return routes
}

func sweepPath(pattern string) string {
	return strings.TrimSuffix(pathParam.ReplaceAllString(pattern, "1"), "*")
}

func refused(w *httptest.ResponseRecorder) bool {
	switch w.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return true
	case http.StatusSeeOther, http.StatusFound:
		return strings.HasPrefix(w.Header().Get("Location"), "/auth/login")
	}
	return false
}

// publicRoutes answer without a sign-in, each for the reason given.
var publicRoutes = map[string]string{
	"GET /":                           "sends anonymous visitors to the landing page",
	"GET /welcome":                    "landing page",
	"GET /healthz":                    "liveness probe",
	"GET /legal":                      "published documents",
	"GET /legal/privacy":              "published documents",
	"GET /legal/terms":                "published documents",
	"GET /legal/security":             "published documents",
	"HEAD /static/*":                  "assets",
	"GET /static/*":                   "assets",
	"GET /auth/login":                 "sign-in",
	"GET /auth/sso/login":             "sign-in",
	"GET /auth/sso/callback":          "sign-in",
	"POST /auth/login":                "sign-in",
	"POST /auth/logout":               "ends a session that may already be gone",
	"POST /portal/invitations/accept": "the invitation token is the credential",
	"GET /api/v1/openapi.json":        "API description",
	"GET /api/v2/openapi.json":        "API description",
}

// selfService routes answer every signed-in user, because they only show or
// change that user's own things or are filtered by permission inside.
var selfService = map[string]string{
	"GET /":                               "home page; figures come from the dashboard API",
	"GET /profile":                        "own account",
	"POST /profile":                       "own account",
	"GET /settings":                       "own preferences",
	"POST /settings":                      "own preferences",
	"POST /settings/security/password":    "own password",
	"GET /auth/mfa/setup":                 "own second factor",
	"POST /auth/mfa/setup":                "own second factor",
	"GET /auth/mfa/verify":                "own second factor",
	"POST /auth/mfa/verify":               "own second factor",
	"GET /api/me":                         "own account",
	"POST /company/select":                "limited to the user's companies",
	"POST /branch/select":                 "limited to the user's companies",
	"GET /api/notifications":              "own notifications",
	"GET /api/notifications/unread-count": "own notifications",
	"POST /api/notifications/{id}/read":   "own notifications",
	"POST /api/notifications/read-all":    "own notifications",
	"GET /api/search":                     "results are filtered by permission",
	"GET /api/dashboard/kpis":             "figures are filtered by permission",
	"GET /api/dashboard/activity":         "own actions",
	"GET /consol":                         "redirects to a guarded page",
	"GET /portal/app":                     "portal shell; data endpoints check the portal account",
	"PUT /portal/profile":                 "own account",
	"POST /portal/analytics/event":        "own usage events",
}

// machineEndpoints authenticate the calling system themselves. The sweep
// still calls them to prove that a caller without a credential gets nothing.
var machineEndpoints = regexp.MustCompile(`^(/api/v[12]/|/webhooks/connectors/|/finance/bankfeeds/webhooks/)`)

func machineRefused(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusBadRequest || w.Code == http.StatusNotFound
}

func TestAccessSweepAnonymous(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			router := newSweepApp(t, profile)
			peer := 0
			var open []string
			for _, e := range sweepRoutes(t, router, profile) {
				key := e.Method + " " + e.Pattern
				if publicRoutes[key] != "" {
					continue
				}
				c := &sweepClient{handler: router, peer: &peer}
				c.open(t)
				w := c.do(e.Method, sweepPath(e.Pattern), nil, nil)
				if refused(w) || (machineEndpoints.MatchString(e.Pattern) && machineRefused(w)) {
					continue
				}
				open = append(open, fmt.Sprintf("%s -> %d", key, w.Code))
			}
			sort.Strings(open)
			require.Empty(t, open, "%d routes answer without a sign-in:\n%s", len(open), strings.Join(open, "\n"))
		})
	}
}

func TestAccessSweepWithoutPermission(t *testing.T) {
	const password = "sweep-password-1"
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			router := newSweepApp(t, profile)
			peer := 0
			c := &sweepClient{handler: router, peer: &peer}
			c.login(t, createSweepUser(t, password), password)
			var open []string
			for _, e := range sweepRoutes(t, router, profile) {
				key := e.Method + " " + e.Pattern
				if publicRoutes[key] != "" || selfService[key] != "" || machineEndpoints.MatchString(e.Pattern) {
					continue
				}
				if w := c.do(e.Method, sweepPath(e.Pattern), nil, nil); !refused(w) {
					open = append(open, fmt.Sprintf("%s -> %d", key, w.Code))
				}
			}
			sort.Strings(open)
			require.Empty(t, open, "%d routes answer a user without permissions:\n%s", len(open), strings.Join(open, "\n"))
		})
	}
}
