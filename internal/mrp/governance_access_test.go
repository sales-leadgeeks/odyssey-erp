package mrp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type stubGovernancePerms struct{ perms []string }

func (s stubGovernancePerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return s.perms, nil
}

func governanceRouter(perms []string) http.Handler {
	h := NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: perms}}, nil)
	r := chi.NewRouter()
	r.Route("/mrp", h.MountRoutes)
	return r
}

func governanceRequest(method, target, user string) *http.Request {
	var req *http.Request
	if method == http.MethodPost {
		req = httptest.NewRequest(method, target, strings.NewReader(url.Values{"record_type": {"BOM"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	sess := &shared.Session{}
	sess.SetUser(user)
	sess.Set("company_id", "1")
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

// The governance routes are split by permission: reading needs mrp.view or
// mrp.manage; the decision form and POST need mrp.quality.approve. Only the
// RBAC outcome (403 or not) is asserted here; page content is covered by the
// governance page tests.
func TestGovernanceRoutePermissionSplit(t *testing.T) {
	cases := []struct {
		perms     []string
		method    string
		path      string
		forbidden bool
	}{
		{[]string{"mrp.manage"}, http.MethodGet, "/mrp/decisions/form", true},
		{[]string{"mrp.manage"}, http.MethodGet, "/mrp/decisions/audit", false},
		{[]string{"mrp.manage"}, http.MethodPost, "/mrp/decisions", true},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/decisions/audit", false},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/gates/BOM/status", false},
		{[]string{"mrp.view"}, http.MethodGet, "/mrp/decisions/form", true},
		{[]string{"mrp.view"}, http.MethodPost, "/mrp/decisions", true},
		{[]string{"mrp.quality.approve"}, http.MethodGet, "/mrp/decisions/form", false},
		{[]string{"mrp.quality.approve"}, http.MethodPost, "/mrp/decisions", false},
		{[]string{"mrp.quality.approve"}, http.MethodGet, "/mrp/decisions/audit", true},
		{nil, http.MethodGet, "/mrp/decisions/audit", true},
		{nil, http.MethodGet, "/mrp/gates/BOM/status", true},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.perms, ",")+" "+tc.method+" "+tc.path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			governanceRouter(tc.perms).ServeHTTP(rr, governanceRequest(tc.method, tc.path, "7"))
			if got := rr.Code == http.StatusForbidden; got != tc.forbidden {
				t.Fatalf("status = %d, want forbidden=%v", rr.Code, tc.forbidden)
			}
		})
	}
}

// POST /mrp/decisions allows five attempts per minute per user; the sixth is
// 429. Another user keeps an independent budget, and a forbidden request is
// rejected before it reaches the limiter.
func TestGovernanceDecisionRateLimit(t *testing.T) {
	router := governanceRouter([]string{"mrp.quality.approve"})
	for i := 1; i <= 5; i++ {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, governanceRequest(http.MethodPost, "/mrp/decisions", "7"))
		if rr.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d rate limited too early", i)
		}
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, governanceRequest(http.MethodPost, "/mrp/decisions", "7"))
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("sixth attempt status = %d, want 429", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Too many signature attempts") {
		t.Fatalf("429 body = %q", rr.Body.String())
	}
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, governanceRequest(http.MethodPost, "/mrp/decisions", "8"))
	if rr.Code == http.StatusTooManyRequests {
		t.Fatal("a different user must have its own budget")
	}

	forbidden := governanceRouter([]string{"mrp.view"})
	for i := 1; i <= 7; i++ {
		rr := httptest.NewRecorder()
		forbidden.ServeHTTP(rr, governanceRequest(http.MethodPost, "/mrp/decisions", "9"))
		if rr.Code != http.StatusForbidden {
			t.Fatalf("forbidden attempt %d status = %d, want 403", i, rr.Code)
		}
	}
}

func TestGovernanceCanSign(t *testing.T) {
	cases := []struct {
		name string
		h    *Handler
		user string
		want bool
	}{
		{"approve", NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: []string{"mrp.view", "MRP.Quality.Approve"}}}, nil), "7", true},
		{"view only", NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: []string{"mrp.view", "mrp.manage"}}}, nil), "7", false},
		{"no reader", NewHandler(nil, rbac.Middleware{}, nil), "7", false},
		{"no user", NewHandler(nil, rbac.Middleware{Service: stubGovernancePerms{perms: []string{"mrp.quality.approve"}}}, nil), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.h.canSign(governanceRequest(http.MethodGet, "/mrp/decisions/audit", tc.user)); got != tc.want {
				t.Fatalf("canSign = %v, want %v", got, tc.want)
			}
		})
	}
}
