package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
		{path: "/finance/ap/exceptions/9/resolve", wantCore: false, wantFinance: true},
		{path: "/permissions/scoped-assignments", wantCore: false, wantFinance: true},
		{path: "/permissions/scoped-assignments/4", wantCore: false, wantFinance: true},
		{path: "/permissions/access-reviews", wantCore: false, wantFinance: true},
		{path: "/permissions/access-reviews/2/decision", wantCore: false, wantFinance: true},
		{path: "/permissions", wantCore: true, wantFinance: true},
		{path: "/documents/search", wantCore: false, wantFinance: false},
		{path: "/documents//search", wantCore: false, wantFinance: false},
		{path: "/cmms/./iot/readings", wantCore: false, wantFinance: false},
		{path: "/cmms/predictive/evaluate", wantCore: false, wantFinance: false},
	} {
		if got := ReleaseProfileV010Core.AllowsPath(test.path); got != test.wantCore {
			t.Errorf("core AllowsPath(%q) = %v, want %v", test.path, got, test.wantCore)
		}
		if got := ReleaseProfileV011Finance.AllowsPath(test.path); got != test.wantFinance {
			t.Errorf("finance AllowsPath(%q) = %v, want %v", test.path, got, test.wantFinance)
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

func TestOnlyFinanceProfileRequiresScopedAccess(t *testing.T) {
	for profile, want := range map[ReleaseProfile]bool{
		ReleaseProfileV010Core:    false,
		ReleaseProfileV011Finance: true,
		ReleaseProfileFull:        false,
		ReleaseProfile("preview"): false,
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
