package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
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

func TestScopedPermissionsApplyOnlyToFinanceProfile(t *testing.T) {
	for profile, want := range map[string]bool{
		string(ReleaseProfileV010Core):    false,
		string(ReleaseProfileV011Finance): true,
		string(ReleaseProfileFull):        false,
		"preview":                         false,
	} {
		if got := releaseProfileScopesPermissions(profile); got != want {
			t.Errorf("releaseProfileScopesPermissions(%q) = %v, want %v", profile, got, want)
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
				applyScopedPermissions(r, releaseProfileScopesPermissions(test.profile), middleware, shared.PermFinanceARView)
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
