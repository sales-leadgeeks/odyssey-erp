package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestParseReleaseProfile(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  ReleaseProfile
		ok    bool
	}{
		{name: "core", input: "v0.10-core", want: ReleaseProfileV010Core, ok: true},
		{name: "finance", input: " V0.11-FINANCE ", want: ReleaseProfileV011Finance, ok: true},
		{name: "full", input: "full", want: ReleaseProfileFull, ok: true},
		{name: "unknown", input: "preview", ok: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseReleaseProfile(test.input)
			if (err == nil) != test.ok || got != test.want {
				t.Fatalf("ParseReleaseProfile(%q) = %q, %v; want %q, ok=%v", test.input, got, err, test.want, test.ok)
			}
		})
	}
}

func TestCoreProfileBlocksPreviewRoutes(t *testing.T) {
	profile := ReleaseProfileV010Core
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "/", want: true},
		{path: "/finance/ap/invoices", want: true},
		{path: "/legal/privacy", want: true},
		{path: "/hr/employees", want: true},
		{path: "/mrp/dispatch", want: true},
		{path: "/documents/search", want: false},
		{path: "/cmms/iot/readings", want: false},
		{path: "/cmms/predictive/models", want: false},
	} {
		if got := profile.AllowsPath(test.path); got != test.want {
			t.Errorf("AllowsPath(%q) = %v, want %v", test.path, got, test.want)
		}
	}
}

func TestReleaseProfileMiddlewareFailsClosed(t *testing.T) {
	handler := ReleaseProfileMiddleware("preview")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("invalid profile status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
}

// The v0.10-core route set is the rc.11 certified list; the v0.11-finance
// profile is cumulative and only adds the finance automation surfaces.
func TestFinanceProfileAddsFinanceAutomationToCorePaths(t *testing.T) {
	for _, test := range []struct {
		path        string
		wantCore    bool
		wantFinance bool
	}{
		{path: "/finance/ar/invoices", wantCore: true, wantFinance: true},
		{path: "/finance/ap/invoices", wantCore: true, wantFinance: true},
		{path: "/finance/bankfeeds", wantCore: false, wantFinance: true},
		{path: "/finance/bankfeeds/imports/1", wantCore: false, wantFinance: true},
		{path: "/finance/forecasting", wantCore: false, wantFinance: true},
		{path: "/finance/treasury", wantCore: false, wantFinance: true},
		{path: "/finance/ap/exceptions", wantCore: false, wantFinance: true},
		{path: "/projects/workspace", wantCore: false, wantFinance: true},
		{path: "/sales/price-lists/1", wantCore: false, wantFinance: true},
		{path: "/tax/settings", wantCore: false, wantFinance: true},
		{path: "/tax", wantCore: true, wantFinance: true},
		{path: "/projects/hours/1", wantCore: false, wantFinance: true},
		{path: "/projects/gantt", wantCore: true, wantFinance: true},
		{path: "/finance/ap/exceptions/9/resolve", wantCore: false, wantFinance: true},
		{path: "/documents/control/4/archive", wantCore: false, wantFinance: true},
		{path: "/permissions/scoped-assignments", wantCore: false, wantFinance: true},
		{path: "/permissions/scoped-assignments/4", wantCore: false, wantFinance: true},
		{path: "/permissions/access-reviews", wantCore: false, wantFinance: true},
		{path: "/permissions/access-reviews/2/decision", wantCore: false, wantFinance: true},
		{path: "/permissions", wantCore: true, wantFinance: true},
		{path: "/documents/search", wantCore: false, wantFinance: false},
		{path: "/documents//search", wantCore: false, wantFinance: false},
		{path: "/cmms/./iot/readings", wantCore: false, wantFinance: false},
		{path: "/cmms/predictive/evaluate", wantCore: false, wantFinance: false},
		{path: "/cmms/sensors", wantCore: false, wantFinance: false},
		{path: "/cmms/dashboard", wantCore: true, wantFinance: true},
		// QMS is served only by the full profile.
		{path: "/qms", wantCore: false, wantFinance: false},
		{path: "/qms/ncrs", wantCore: false, wantFinance: false},
		{path: "/qms/holds", wantCore: false, wantFinance: false},
		{path: "/qms/dashboard", wantCore: false, wantFinance: false},
	} {
		if got := ReleaseProfileV010Core.AllowsPath(test.path); got != test.wantCore {
			t.Errorf("core AllowsPath(%q) = %v, want %v", test.path, got, test.wantCore)
		}
		if got := ReleaseProfileV011Finance.AllowsPath(test.path); got != test.wantFinance {
			t.Errorf("finance AllowsPath(%q) = %v, want %v", test.path, got, test.wantFinance)
		}
	}
}

func TestFullProfileServesQMS(t *testing.T) {
	for _, path := range []string{"/qms/ncrs", "/qms/dashboard"} {
		if !ReleaseProfileFull.AllowsPath(path) {
			t.Errorf("full AllowsPath(%q) = false, want true", path)
		}
	}
}

func TestUnknownReleaseProfileAllowsNoPaths(t *testing.T) {
	if (ReleaseProfile("preview")).AllowsPath("/") {
		t.Fatal("unknown release profile allowed the root path")
	}
	if got := ReleaseProfile("preview").AllowedPathPrefixes(); got != nil {
		t.Fatalf("unknown release profile prefixes = %v, want nil", got)
	}
}

func TestAllProfilesButCoreRequireScopedAccess(t *testing.T) {
	for profile, want := range map[ReleaseProfile]bool{
		ReleaseProfileV010Core:    false,
		ReleaseProfileV011Finance: true,
		ReleaseProfileFull:        true,
	} {
		if got := profile.RequiresScopedAccess(); got != want {
			t.Errorf("RequiresScopedAccess(%q) = %v, want %v", profile, got, want)
		}
	}
}

func TestReleaseProfileMiddlewareReturnsNotFoundForPreviewRoute(t *testing.T) {
	handler := ReleaseProfileMiddleware(string(ReleaseProfileV010Core))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/cmms/iot/readings", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("preview route status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
}

func TestBlockedPathPrefixesOnlyForCore(t *testing.T) {
	want := []string{
		"/accounting/account-mappings",
		"/accounting/advances",
		"/accounting/budgets",
		"/accounting/exchange-rates", "/accounting/opening",
		"/accounting/revaluations",
		"/auth/forgotten",
		"/auth/new-password",
		"/auth/provider",
		"/documents/control",
		"/finance/ap/advances",
		"/finance/ap/exceptions",
		"/finance/ap/matching",
		"/finance/ap/matching-policies",
		"/finance/ap/payment-reversals", "/finance/ap/received",
		"/finance/ar/advances",
		"/finance/ar/payment-reversals",
		"/finance/banking/imports",
		"/finance/banking/pending",
		"/finance/banking/till",
		"/masterdata/import",
		"/permissions/access-reviews",
		"/permissions/scoped-assignments",
		"/pos/history",
		"/projects/hours",
		"/projects/workspace",
		"/sales/customer-groups",
		"/sales/price-lists",
		"/sales/prices",
		"/tax/coretax",
		"/tax/settings",
	}
	if got := ReleaseProfileV010Core.BlockedPathPrefixes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("v0.10-core BlockedPathPrefixes() = %v, want %v", got, want)
	}
	for _, blocked := range want {
		if ReleaseProfileV010Core.AllowsPath(blocked) {
			t.Errorf("v0.10-core allows blocked prefix %q", blocked)
		}
		if !ReleaseProfileV011Finance.AllowsPath(blocked) {
			t.Errorf("v0.11-finance must serve %q", blocked)
		}
	}
	for _, profile := range []ReleaseProfile{ReleaseProfileV011Finance, ReleaseProfileFull} {
		if got := profile.BlockedPathPrefixes(); len(got) != 0 {
			t.Errorf("%s BlockedPathPrefixes() = %v, want none", profile, got)
		}
	}
	// The returned slice is a copy.
	ReleaseProfileV010Core.BlockedPathPrefixes()[0] = "/mutated"
	if got := ReleaseProfileV010Core.BlockedPathPrefixes()[0]; got != want[0] {
		t.Fatalf("BlockedPathPrefixes() aliases package state: first = %q", got)
	}
}

func TestWorkspaceFieldsExposeBlockedPrefixesForCoreOnly(t *testing.T) {
	encode := func(name string, profile ReleaseProfile) map[string]any {
		raw, err := json.Marshal(releaseProfileWorkspaceFields(name, profile))
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}

	core := encode("v0.10-core", ReleaseProfileV010Core)
	blocked, ok := core["blockedPathPrefixes"].([]any)
	if !ok || len(blocked) != 32 || blocked[8] != "/auth/provider" {
		t.Fatalf("v0.10-core blockedPathPrefixes = %v", core["blockedPathPrefixes"])
	}
	if core["releaseProfile"] != "v0.10-core" {
		t.Fatalf("releaseProfile = %v", core["releaseProfile"])
	}

	for name, profile := range map[string]ReleaseProfile{
		"v0.11-finance": ReleaseProfileV011Finance,
		"full":          ReleaseProfileFull,
	} {
		if _, present := encode(name, profile)["blockedPathPrefixes"]; present {
			t.Errorf("%s must not expose blockedPathPrefixes", name)
		}
	}
}

// TestCoreServesWhatItWasReleasedWith: a route that a later module adds under a prefix of v0.10-core belongs to
// the other profiles.
func TestCoreServesWhatItWasReleasedWith(t *testing.T) {
	for route, core := range map[string]bool{
		"GET /payroll":               true,
		"POST /payroll/{id}/submit":  true,
		"GET /payroll/{id}":          false,
		"GET /payroll/settings":      false,
		"GET /accounting/coa":        true,
		"POST /accounting/coa":       false,
		"/payroll":                   true,
		"/finance/treasury/x":        false,
		"GET /procurement/grns/{id}": false,
	} {
		if got := ReleaseProfileV010Core.Offers(route); got != core {
			t.Errorf("core offers %q: %v, want %v", route, got, core)
		}
		if strings.HasPrefix(route, "/finance/treasury") {
			continue
		}
		if !ReleaseProfileV011Finance.Offers(route) || !ReleaseProfileFull.Offers(route) {
			t.Errorf("a later profile does not offer %q", route)
		}
	}

	// The middleware asks for the route that the request takes, not only for its path.
	router := chi.NewRouter()
	router.Use(ReleaseProfileMiddleware("v0.10-core"))
	router.Route("/payroll", func(r chi.Router) {
		ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
		r.Get("/", ok)
		r.Get("/{id}", ok)
		r.Get("/settings", ok)
		r.Post("/{id}/submit", ok)
	})
	for request, want := range map[string]int{"GET /payroll": 200, "GET /payroll/": 200, "GET /payroll/7": 404, "GET /payroll/settings": 404, "POST /payroll/7/submit": 200, "GET /payroll/7/submit": 405} {
		method, path, _ := strings.Cut(request, " ")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", request, w.Code, want)
		}
	}
}
