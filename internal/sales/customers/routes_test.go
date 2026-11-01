package customers

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// permissionReader grants a fixed permission set (the arPermissionReader
// fake of internal/ar/handler_test.go).
type permissionReader struct{ permissions []string }

func (p permissionReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p.permissions, nil
}

// mountedCustomerRouter mounts the real MountRoutes (RBAC included) with a
// user holding exactly perms.
func mountedCustomerRouter(t *testing.T, repo *memoryRepo, perms ...string) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(repo), templates, shared.NewCSRFManager("secret"), rbac.Middleware{Service: permissionReader{permissions: perms}})
	r := chi.NewRouter()
	h.MountRoutes(r)
	return r
}

// TestCustomerDeactivateRoutesRequireDeletePermission: deactivate and
// reactivate are guarded by sales.customer.delete; sales.customer.edit alone
// is not enough. With the permission the customer's is_active flips and the
// handler redirects (303) to the detail page.
func TestCustomerDeactivateRoutesRequireDeletePermission(t *testing.T) {
	cases := []struct {
		name       string
		target     string
		perms      []string
		startAlive bool
		want       int
		wantActive bool
	}{
		{"deactivate with edit only", "/customers/1/deactivate", []string{shared.PermCustomerEdit}, true, http.StatusForbidden, true},
		{"deactivate with delete", "/customers/1/deactivate", []string{shared.PermCustomerDelete}, true, http.StatusSeeOther, false},
		{"reactivate with edit only", "/customers/1/reactivate", []string{shared.PermCustomerEdit}, false, http.StatusForbidden, false},
		{"reactivate with delete", "/customers/1/reactivate", []string{shared.PermCustomerDelete}, false, http.StatusSeeOther, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemoryRepo()
			repo.customers[1] = &Customer{ID: 1, CompanyID: 1, Code: "C1", Name: "One", IsActive: tc.startAlive}
			rec := httptest.NewRecorder()
			mountedCustomerRouter(t, repo, tc.perms...).ServeHTTP(rec, sessionRequest(t, http.MethodPost, tc.target, nil, "7", "1"))
			require.Equal(t, tc.want, rec.Code, "POST %s with %v: %s", tc.target, tc.perms, rec.Body.String())
			require.Equal(t, tc.wantActive, repo.customers[1].IsActive)
			if tc.want == http.StatusSeeOther {
				require.Equal(t, "/sales/customers/1", rec.Header().Get("Location"))
			}
		})
	}
}

// TestCustomerDeactivateIsCompanyScoped: a company 1 session cannot
// deactivate company 2's customer; it answers 404 and writes nothing.
func TestCustomerDeactivateIsCompanyScoped(t *testing.T) {
	repo := newMemoryRepo()
	repo.customers[1] = &Customer{ID: 1, CompanyID: 2, Code: "C2", Name: "Two", IsActive: true}
	rec := httptest.NewRecorder()
	mountedCustomerRouter(t, repo, shared.PermCustomerDelete).ServeHTTP(rec, sessionRequest(t, http.MethodPost, "/customers/1/deactivate", nil, "7", "1"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.True(t, repo.customers[1].IsActive)
	require.Zero(t, repo.updates)
	require.Equal(t, []int64{1}, repo.companies)
}

// TestCustomerDeactivateRejectsInvalidID: a non-numeric or non-positive id
// answers 400 before the service is called.
func TestCustomerDeactivateRejectsInvalidID(t *testing.T) {
	for _, target := range []string{"/customers/abc/deactivate", "/customers/0/reactivate", "/customers/-1/deactivate"} {
		repo := newMemoryRepo()
		rec := httptest.NewRecorder()
		mountedCustomerRouter(t, repo, shared.PermCustomerDelete).ServeHTTP(rec, sessionRequest(t, http.MethodPost, target, nil, "7", "1"))
		require.Equal(t, http.StatusBadRequest, rec.Code, target)
		require.Empty(t, repo.companies, target)
	}
}

// TestCustomerDetailShowsActivationButtonWithCSRF: the detail page offers
// Deactivate for an active customer and Reactivate for an inactive one, each
// as a POST form carrying the CSRF token.
func TestCustomerDetailShowsActivationButtonWithCSRF(t *testing.T) {
	for _, tc := range []struct {
		active      bool
		want, avoid string
	}{
		{true, `action="/sales/customers/1/deactivate"`, `/reactivate"`},
		{false, `action="/sales/customers/1/reactivate"`, `/deactivate"`},
	} {
		repo := newMemoryRepo()
		repo.customers[1] = &Customer{ID: 1, CompanyID: 1, Code: "C1", Name: "One", Country: "ID", IsActive: tc.active}
		rec := httptest.NewRecorder()
		mountedCustomerRouter(t, repo, shared.PermCustomerView).ServeHTTP(rec, sessionRequest(t, http.MethodGet, "/customers/1", nil, "7", "1"))
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		i := strings.Index(body, tc.want)
		require.GreaterOrEqual(t, i, 0, "active=%v: missing %s", tc.active, tc.want)
		require.NotContains(t, body, tc.avoid, "active=%v", tc.active)
		form := body[i:]
		form = form[:strings.Index(form, "</form>")]
		require.Contains(t, form, `name="csrf_token" value="`)
		require.NotContains(t, form, `name="csrf_token" value=""`)
	}
}
