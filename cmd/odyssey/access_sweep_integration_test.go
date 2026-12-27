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
	"sync"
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
	key     string // Idempotency-Key of what sendJSON sends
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
	return c.sendAs("application/json", method, path, body)
}

func (c *sweepClient) sendAs(contentType, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("X-CSRF-Token", c.csrf)
	r.Header.Set("Idempotency-Key", c.key)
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
		"REQUESTS_PER_USER_MINUTE": "1000000", // a sweep is one user in a hurry
		"APP_ENV":                  "development", "RELEASE_PROFILE": profile, "REDIS_ADDR": redis.Addr(),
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
	router, cleanup, err := buildRouter(context.Background(), cfg, warnings(t))
	require.NoError(t, err)
	t.Cleanup(cleanup)
	return router
}

// warnings keeps what the application warns about, and shows it if the test fails: a page does not say what went wrong.
func warnings(t *testing.T) *slog.Logger {
	var mu sync.Mutex
	var kept strings.Builder
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if t.Failed() && kept.Len() > 0 {
			t.Logf("The application warned:\n%s", kept.String())
		}
	})
	return slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return kept.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelWarn}))
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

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
			if parsed.Serves(e.Method, e.Pattern) {
				routes = append(routes, e)
			}
		}
	}
	require.NotEmpty(t, routes)
	return routes
}

// noSuchRecord is no record of anyone: one of another company is answered with
// 404 before the permission is read, and that is not what the sweeps ask.
const noSuchRecord = "999999999"

func sweepPath(pattern string) string {
	pattern = strings.Replace(pattern, "/files/{kind}", "/files/ar-invoice", 1) // the kind says which right is needed
	return strings.TrimSuffix(pathParam.ReplaceAllString(pattern, noSuchRecord), "*")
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
	"GET /":                             "sends anonymous visitors to the landing page",
	"GET /welcome":                      "landing page",
	"GET /healthz":                      "liveness probe",
	"GET /pay/done":                     "where customers land who have paid",
	"GET /legal":                        "published documents",
	"GET /legal/privacy":                "published documents",
	"GET /legal/terms":                  "published documents",
	"GET /legal/security":               "published documents",
	"HEAD /static/*":                    "assets",
	"GET /static/*":                     "assets",
	"GET /auth/login":                   "sign-in",
	"GET /auth/sso/login":               "sign-in",
	"GET /auth/sso/callback":            "sign-in",
	"GET /auth/provider/{connectionID}": "sign-in",
	"GET /auth/provider/{connectionID}/return":     "sign-in",
	"GET /auth/provider/enter":                     "sign-in",
	"POST /auth/provider/enter":                    "sign-in; without a confirmed identity in the session it leads to the form",
	"GET /auth/provider/link":                      "sends whoever is not signed in to the form",
	"POST /auth/provider/link":                     "sends whoever is not signed in to the form",
	"POST /auth/provider/link/{identityID}/remove": "sends whoever is not signed in to the form",
	"POST /auth/login":                             "sign-in",
	"GET /auth/forgotten":                          "for whoever cannot sign in; TestAForgottenPassword covers that it tells nothing about accounts",
	"POST /auth/forgotten":                         "the same answer for every address, and at most three mails an hour for one",
	"GET /auth/new-password":                       "a form without data; the token of the mail, which is sent with it, is the credential",
	"POST /auth/new-password":                      "the token of the mail is the credential; without it nothing happens",
	"POST /auth/logout":                            "ends a session that may already be gone",
	"POST /portal/invitations/accept":              "the invitation token is the credential",
	"GET /metrics/prometheus":                      "refuses with 403; TestMetricsToken covers its credential",
	"GET /api/v1/openapi.json":                     "API description",
	"GET /api/v2/openapi.json":                     "API description",
}

// selfService routes answer every signed-in user, because they only show or
// change that user's own things or are filtered by permission inside.
var selfService = map[string]string{
	"GET /":                                 "home page; figures come from the dashboard API",
	"GET /profile":                          "own account",
	"POST /profile":                         "own account",
	"GET /settings":                         "own preferences",
	"POST /settings":                        "own preferences",
	"GET /notices":                          "own notices",
	"POST /notices/read":                    "own notices",
	"GET /settings/notices":                 "own preferences",
	"POST /settings/notices":                "own preferences",
	"POST /settings/notices/number":         "own phone number",
	"POST /settings/notices/number/prove":   "own phone number",
	"POST /settings/notices/number/restart": "own phone number",
	"POST /settings/notices/number/remove":  "own phone number",
	"POST /settings/security/password":      "own password",
	"GET /auth/mfa/setup":                   "own second factor",
	"POST /auth/mfa/setup":                  "own second factor",
	"GET /auth/mfa/verify":                  "own second factor",
	"POST /auth/mfa/verify":                 "own second factor",
	"GET /api/me":                           "own account",
	"POST /company/select":                  "limited to the user's companies",
	"POST /branch/select":                   "limited to the user's companies",
	"GET /api/notifications":                "own notifications",
	"GET /api/notifications/unread-count":   "own notifications",
	"POST /api/notifications/{id}/read":     "own notifications",
	"POST /api/notifications/read-all":      "own notifications",
	"GET /api/search":                       "results are filtered by permission",
	"GET /api/dashboard/kpis":               "figures are filtered by permission",
	"GET /api/dashboard/activity":           "own actions",
	"GET /consol":                           "redirects to a guarded page",
	"GET /portal/app":                       "portal shell; data endpoints check the portal account",
	"POST /portal/company":                  "limited to the user's memberships",
	"PUT /portal/profile":                   "own account",
	"POST /portal/analytics/event":          "own usage events",
}

// machineEndpoints authenticate the calling system themselves. The sweep
// still calls them to prove that a caller without a credential gets nothing.
var machineEndpoints = regexp.MustCompile(`^(/api/v[12]/|/webhooks/connectors/|/finance/bankfeeds/webhooks/)`)

// isMachineEndpoint leaves out the one API route that acts for a signed-in
// user: creating the first key.
func isMachineEndpoint(pattern string) bool {
	return machineEndpoints.MatchString(pattern) && !strings.HasSuffix(pattern, "/keys/bootstrap")
}

// machineRefused calls the endpoint the way a system does, with no session or
// CSRF token and a credential that is not valid, and expects its own refusal.
func machineRefused(c *sweepClient, e app.RouteEntry) (*httptest.ResponseRecorder, bool) {
	stranger := &sweepClient{handler: c.handler, peer: c.peer}
	w := stranger.do(e.Method, sweepPath(e.Pattern), nil, http.Header{"X-Api-Key": {"odk_unknown"}, "Accept": {"application/json"}})
	if strings.HasPrefix(e.Pattern, "/api/") {
		return w, w.Code == http.StatusUnauthorized
	}
	// An unknown provider or connection. 403 would be the CSRF check, which a
	// provider cannot pass.
	return w, w.Code == http.StatusBadRequest || w.Code == http.StatusNotFound || w.Code == http.StatusUnauthorized
}

func TestAccessSweepAnonymous(t *testing.T) {
	t.Setenv("APP_BASE_URL", "https://erp.example.test") // without it some pages only say that they are off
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
				if isMachineEndpoint(e.Pattern) {
					if w, ok := machineRefused(c, e); !ok {
						open = append(open, fmt.Sprintf("%s -> %d (machine caller)", key, w.Code))
					}
					continue
				}
				w := c.do(e.Method, sweepPath(e.Pattern), nil, nil)
				if refused(w) {
					if e.Method != http.MethodGet {
						continue
					}
					// The same address opened in a browser leads to sign-in.
					w = c.do(e.Method, sweepPath(e.Pattern), nil, http.Header{"Accept": {"text/html"}})
					if w.Code == http.StatusSeeOther && strings.HasPrefix(w.Header().Get("Location"), "/auth/login") {
						continue
					}
				}
				open = append(open, fmt.Sprintf("%s -> %d", key, w.Code))
			}
			sort.Strings(open)
			require.Empty(t, open, "%d routes answer without a sign-in:\n%s", len(open), strings.Join(open, "\n"))
		})
	}
}

func TestAccessSweepWithoutPermission(t *testing.T) {
	t.Setenv("APP_BASE_URL", "https://erp.example.test")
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
				if publicRoutes[key] != "" || selfService[key] != "" || isMachineEndpoint(e.Pattern) {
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

// TestScopedProfileReadsPermissionsInTheActiveCompany gives a user ledger
// rights in one company only and lets them work in another. v0.11-finance is
// the profile that promises to tell the two apart.
func TestScopedProfileReadsPermissionsInTheActiveCompany(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	home, homeCustomer, _ := f.company("A")
	away, awayCustomer, _ := f.company("B")
	user := f.user("member", home)
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, "ledger-"+f.suffix)
	for _, p := range []string{"finance.gl.view", "finance.gl.edit", "logistics.fleet.view", "logistics.freight.view", "report.view", "pos.view", "portal.manage", "org.view"} {
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=$2`, role, p)
	}
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, away, user, role)
	c := f.signIn("member")
	pages := []string{"/accounting/gl", "/finance/banking/accounts", "/logistics/fleet", "/logistics/freight", "/report/ping", "/pos/terminal", "/pos/catalog", "/settings/integrations", "/portal/chat?context=customer:%d"}
	in := func(company, customer int64, want int) {
		t.Helper()
		c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(company)}}, nil)
		for _, page := range pages {
			if strings.Contains(page, "%d") {
				page = fmt.Sprintf(page, customer)
			}
			require.Equal(t, want, c.do(http.MethodGet, page, nil, nil).Code, "company %d, %s", company, page)
		}
	}
	in(home, homeCustomer, http.StatusForbidden)
	require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, "/finance/banking/accounts", url.Values{"name": {"x"}}, nil).Code)
	in(away, awayCustomer, http.StatusOK)
}

// installationWide lists what administers the installation and not a company:
// its permission comes from a role held globally, in every profile.
var installationWide = regexp.MustCompile(`^/(roles|jobs|metrics)(/|$)`)

// TestScopedProfileSweep gives a user every permission, but in one company,
// and sweeps every route while they work in another where they hold none.
func TestScopedProfileSweep(t *testing.T) {
	for _, profile := range []string{"v0.11-finance", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			home, _, _ := f.company("A")
			away, _, _ := f.company("B")
			user := f.user("member", home)
			role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, "all-"+f.suffix)
			f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions`, role)
			f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
			f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, away, user, role)
			c := f.signIn("member")
			require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(home)}}, nil).Code)
			var open []string
			for _, e := range sweepRoutes(t, f.router, profile) {
				key := e.Method + " " + e.Pattern
				if publicRoutes[key] != "" || selfService[key] != "" || isMachineEndpoint(e.Pattern) || installationWide.MatchString(e.Pattern) {
					continue
				}
				if w := c.do(e.Method, sweepPath(e.Pattern), nil, nil); !refused(w) {
					open = append(open, fmt.Sprintf("%s -> %d", key, w.Code))
				}
			}
			sort.Strings(open)
			require.Empty(t, open, "%d routes read permissions held in another company:\n%s", len(open), strings.Join(open, "\n"))
		})
	}
}

func TestMetricsToken(t *testing.T) {
	t.Setenv("METRICS_TOKEN", "scrape-me")
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	f.user("operator", company, "system.operations.view")
	f.user("other", company)
	scrape := func(authorization string) int {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		return c.do(http.MethodGet, "/metrics/prometheus", nil, http.Header{"Authorization": {authorization}}).Code
	}
	require.Equal(t, http.StatusOK, scrape("Bearer scrape-me"))
	for _, wrong := range []string{"", "Bearer ", "Bearer scrape-m", "Bearer scrape-me ", "scrape-me", "Basic scrape-me"} {
		require.Equal(t, http.StatusForbidden, scrape(wrong), wrong)
	}
	require.Equal(t, http.StatusOK, f.signIn("operator").do(http.MethodGet, "/metrics/prometheus", nil, nil).Code)
	require.Equal(t, http.StatusForbidden, f.signIn("other").do(http.MethodGet, "/metrics/prometheus", nil, nil).Code)
}

func TestAPIKeyHeaderSkipsCSRFOnlyForCallsItAuthenticates(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	f.user("integrator", company, "api.manage")
	c := f.signIn("integrator")
	c.csrf = "forged"
	r := func(path string) int {
		return c.do(http.MethodPost, path, nil, http.Header{"X-Api-Key": {"junk"}}).Code
	}
	require.Equal(t, http.StatusForbidden, r("/api/v1/keys/bootstrap"), "acts on the session, so CSRF applies")
	require.Equal(t, http.StatusUnauthorized, r("/api/v1/projects"), "judged by the key")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM api_keys WHERE company_id=$1`, company))
}

func TestAnonymousWebhookStoresNothing(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	connection := f.id(`INSERT INTO connector_connections(company_id,type,provider,name,secret_ref,status) VALUES($1,'identity','oidc','suite','x','healthy') RETURNING id`, company)
	path := fmt.Sprintf("/webhooks/connectors/%d/%d", company, connection)
	c := &sweepClient{handler: f.router, peer: &f.peer}
	require.GreaterOrEqual(t, c.sendJSON(http.MethodPost, path, `{"event":"x"}`).Code, 400)
	require.Equal(t, http.StatusRequestEntityTooLarge, c.sendJSON(http.MethodPost, path, strings.Repeat("x", 3<<20)).Code)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM connector_inbox_events WHERE connection_id=$1`, connection))
}
