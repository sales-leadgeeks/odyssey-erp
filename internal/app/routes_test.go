package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	cmmshttp "github.com/odyssey-erp/odyssey-erp/internal/cmms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	qmshttp "github.com/odyssey-erp/odyssey-erp/internal/qms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type forecastRoutePermissionReader struct {
	permissions []string
}

func (r forecastRoutePermissionReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return r.permissions, nil
}

func (r forecastRoutePermissionReader) EffectivePermissionsInScope(context.Context, int64, rbac.AccessScope, time.Time) ([]string, error) {
	return r.permissions, nil
}

func forecastRouteRequest(method string) *http.Request {
	session := &shared.Session{}
	session.SetUser("42")
	session.Set("company_id", "7")
	request := httptest.NewRequest(method, "/runs?scenario_id=3", nil)
	return request.WithContext(shared.ContextWithSession(request.Context(), session))
}

func TestWalkRoutesEnumeratesNestedRouters(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/", func(http.ResponseWriter, *http.Request) {})
	router.Route("/accounting", func(r chi.Router) {
		r.Get("/pnl", func(http.ResponseWriter, *http.Request) {})
		r.Get("/journals/{id}", func(http.ResponseWriter, *http.Request) {})
		r.Post("/journals", func(http.ResponseWriter, *http.Request) {})
	})

	entries, err := WalkRoutes(router)
	if err != nil {
		t.Fatal(err)
	}

	got := make(map[string]string, len(entries))
	for _, entry := range entries {
		got[entry.Pattern] = entry.Method
	}
	for pattern, method := range map[string]string{
		"/":                         http.MethodGet,
		"/accounting/pnl":           http.MethodGet,
		"/accounting/journals/{id}": http.MethodGet,
	} {
		if got[pattern] != method {
			t.Errorf("route %q method = %q, want %q", pattern, got[pattern], method)
		}
	}
	if _, ok := got["/accounting/journals"]; !ok {
		t.Error("POST /accounting/journals missing from walk")
	}

	// Nested routers must not leak doubled or trailing slashes into patterns,
	// since consumers match on the exact string.
	for _, entry := range entries {
		if strings.Contains(entry.Pattern, "//") {
			t.Errorf("pattern %q contains a doubled slash", entry.Pattern)
		}
		if len(entry.Pattern) > 1 && strings.HasSuffix(entry.Pattern, "/") {
			t.Errorf("pattern %q has a trailing slash", entry.Pattern)
		}
	}
}

func TestWalkRoutesRejectsNonChiHandler(t *testing.T) {
	if _, err := WalkRoutes(http.NotFoundHandler()); err == nil {
		t.Fatal("expected an error for a handler that is not a chi router")
	}
}

func TestWriteRoutesEmitsParsableJSON(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/jobs", func(http.ResponseWriter, *http.Request) {})

	recorder := httptest.NewRecorder()
	if err := WriteRoutes(router, recorder.Body); err != nil {
		t.Fatal(err)
	}

	var entries []RouteEntry
	if err := json.Unmarshal(recorder.Body.Bytes(), &entries); err != nil {
		t.Fatalf("route dump is not valid JSON: %v", err)
	}
	if len(entries) != 1 || entries[0].Pattern != "/jobs" || entries[0].Method != http.MethodGet {
		t.Fatalf("unexpected dump: %+v", entries)
	}
}

func TestWriteRoutesForProfileFiltersUnsupportedRoutes(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/finance/ar/invoices", func(http.ResponseWriter, *http.Request) {})
	router.Get("/finance/treasury/payments", func(http.ResponseWriter, *http.Request) {})
	router.Get("/documents/search", func(http.ResponseWriter, *http.Request) {})

	var output strings.Builder
	if err := WriteRoutesForProfile(router, string(ReleaseProfileV010Core), &output); err != nil {
		t.Fatal(err)
	}

	var entries []RouteEntry
	if err := json.Unmarshal([]byte(output.String()), &entries); err != nil {
		t.Fatalf("profile route dump is not valid JSON: %v", err)
	}
	got := make(map[string]bool, len(entries))
	for _, entry := range entries {
		got[entry.Pattern] = true
	}
	if !got["/finance/ar/invoices"] {
		t.Error("core route missing from bounded profile dump")
	}
	for _, blocked := range []string{"/finance/treasury/payments", "/documents/search"} {
		if got[blocked] {
			t.Errorf("blocked route %q present in bounded profile dump", blocked)
		}
	}
}

func TestForecastRouteRequiresManagePermissionToTriggerRun(t *testing.T) {
	router := chi.NewRouter()
	reader := forecastRoutePermissionReader{permissions: []string{shared.PermFinanceForecastView}}
	middleware := rbac.Middleware{Service: reader}
	mountForecastingRoutes(router, forecasting.NewHandler(nil), true, middleware)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, forecastRouteRequest(http.MethodPost))

	if response.Code != http.StatusForbidden {
		t.Fatalf("forecast trigger status = %d, want %d", response.Code, http.StatusForbidden)
	}
}

// scopeSplitReader grants a permission through the legacy user_roles path but
// nothing through rbac_user_role_assignments.
type scopeSplitReader struct{ legacy []string }

func (r scopeSplitReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return r.legacy, nil
}

func (r scopeSplitReader) EffectivePermissionsInScope(context.Context, int64, rbac.AccessScope, time.Time) ([]string, error) {
	return nil, nil
}

func TestScopedPermissionsApplyToAllProfilesButCore(t *testing.T) {
	for profile, want := range map[string]bool{
		string(ReleaseProfileV010Core):    false,
		string(ReleaseProfileV011Finance): true,
		string(ReleaseProfileFull):        true,
		"preview":                         false, // unknown profiles serve nothing
	} {
		if got := ScopesPermissions(profile); got != want {
			t.Errorf("ScopesPermissions(%q) = %v, want %v", profile, got, want)
		}
	}
}

// Under v0.10-core a user whose user_roles grant the permission is allowed even
// without a matching scoped assignment; v0.11-finance requires the assignment.
func TestCoreProfileIgnoresScopedAssignments(t *testing.T) {
	middleware := rbac.Middleware{Service: scopeSplitReader{legacy: []string{shared.PermFinanceARView}}}
	tests := []struct {
		profile string
		want    int
	}{
		{string(ReleaseProfileV010Core), http.StatusOK},
		{string(ReleaseProfileV011Finance), http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.profile, func(t *testing.T) {
			router := chi.NewRouter()
			router.Route("/runs", func(r chi.Router) {
				applyScopedPermissions(r, ScopesPermissions(test.profile), middleware, shared.PermFinanceARView)
				// Module handlers authorize with RequireAny, which reads
				// user_roles unless the group is marked as scoped.
				r.With(middleware.RequireAny(shared.PermFinanceARView)).Get("/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
			})

			response := httptest.NewRecorder()
			request := forecastRouteRequest(http.MethodGet)
			request.URL.Path = "/runs/"
			router.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("%s status = %d, want %d", test.profile, response.Code, test.want)
			}
		})
	}
}

// qualityRouter builds the full application router for releaseProfile with
// the CMMS and QMS handlers mounted (nil services; the tests below stop at the
// profile, company and permission gates or render the static dashboards) and
// returns a session cookie for user 42. companyID "" leaves the session
// without an active company.
func qualityRouter(t *testing.T, releaseProfile, companyID string, permissions []string) (http.Handler, *http.Cookie) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("view engine: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := shared.NewSessionManager(client, "session", "secret", time.Hour, false)
	csrf := shared.NewCSRFManager("csrfsecret")
	middleware := rbac.Middleware{Service: forecastRoutePermissionReader{permissions: permissions}}

	router := NewRouter(RouterParams{
		Logger:         logger,
		Config:         &Config{ReleaseProfile: releaseProfile},
		Templates:      engine,
		SessionManager: sessions,
		CSRFManager:    csrf,
		RBACMiddleware: middleware,
		CMMSHandler:    cmmshttp.NewHandler(logger, nil, engine, csrf, middleware, nil),
		QMSHandler:     qmshttp.NewHandler(logger, nil, engine, csrf, middleware, nil, nil),
	})

	seedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	sess, err := sessions.Load(context.Background(), seedReq)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	sess.SetUser("42")
	if companyID != "" {
		sess.Set("company_id", companyID)
	}
	rec := httptest.NewRecorder()
	if err := sessions.Commit(context.Background(), rec, seedReq, sess); err != nil {
		t.Fatalf("commit session: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("session cookie missing")
	}
	return router, cookies[0]
}

func serveWithCookie(router http.Handler, cookie *http.Cookie, path string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func allQualityViewPermissions() []string {
	return append(append([]string(nil), cmmsViewPermissions...), qmsViewPermissions...)
}

// QMS is served only by the full profile: both bounded profiles answer every
// /qms path with 404 even for a user holding every QMS permission.
func TestBoundedProfilesServeNoQMSPath(t *testing.T) {
	for _, profile := range []ReleaseProfile{ReleaseProfileV010Core, ReleaseProfileV011Finance} {
		router, cookie := qualityRouter(t, string(profile), "7", allQualityViewPermissions())
		for _, path := range []string{"/qms/ncrs/", "/qms/dashboard", "/qms/capas/", "/qms/holds"} {
			if got := serveWithCookie(router, cookie, path); got != http.StatusNotFound {
				t.Errorf("%s GET %s = %d, want 404", profile, path, got)
			}
		}
	}
}

func TestQualityDashboardsRequireViewPermission(t *testing.T) {
	router, cookie := qualityRouter(t, string(ReleaseProfileFull), "7", []string{shared.PermFinanceARView})
	for _, path := range []string{"/cmms/dashboard", "/qms/dashboard"} {
		if got := serveWithCookie(router, cookie, path); got != http.StatusForbidden {
			t.Errorf("GET %s without view permission = %d, want 403", path, got)
		}
	}
}

func TestQualityDashboardsRequireActiveCompany(t *testing.T) {
	router, cookie := qualityRouter(t, string(ReleaseProfileFull), "", allQualityViewPermissions())
	for _, path := range []string{"/cmms/dashboard", "/qms/dashboard", "/qms/ncrs/"} {
		if got := serveWithCookie(router, cookie, path); got != http.StatusForbidden {
			t.Errorf("GET %s without active company = %d, want 403", path, got)
		}
	}
}

// Whoever may see them gets as far as the database, which this test does not have. What they show is in
// TestStartPagesShowTheirCompany.
func TestQualityDashboardsAreOpenToViewers(t *testing.T) {
	cases := map[string]string{
		"/cmms/dashboard": shared.PermCMMSWorkOrderView,
		"/qms/dashboard":  shared.PermQMSHoldView,
	}
	for path, permission := range cases {
		router, cookie := qualityRouter(t, string(ReleaseProfileFull), "7", []string{permission})
		if got := serveWithCookie(router, cookie, path); got != http.StatusServiceUnavailable {
			t.Errorf("GET %s with %s = %d, want 503", path, permission, got)
		}
	}
	// The CMMS dashboard stays in the v0.10-core release.
	router, cookie := qualityRouter(t, string(ReleaseProfileV010Core), "7", []string{shared.PermCMMSAssetView})
	if got := serveWithCookie(router, cookie, "/cmms/dashboard"); got != http.StatusServiceUnavailable {
		t.Errorf("v0.10-core GET /cmms/dashboard = %d, want 503", got)
	}
}
