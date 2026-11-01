package quotations

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// permissionReader grants a fixed permission set (the arPermissionReader
// fake of internal/ar/handler_test.go).
type permissionReader struct{ permissions []string }

func (p permissionReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p.permissions, nil
}

// mountedQuotationRouter mounts the real MountRoutes (RBAC included) with a
// user holding exactly perms.
func mountedQuotationRouter(t *testing.T, perms ...string) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	custRepo := &customerListRepo{}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(newMemoryRepo(), custRepo), customers.NewService(custRepo), nil,
		templates, shared.NewCSRFManager("secret"), rbac.Middleware{Service: permissionReader{permissions: perms}})
	r := chi.NewRouter()
	h.MountRoutes(r)
	return r
}

// TestQuotationRoutesEnforceDeclaredPermissions: reject is guarded by
// sales.quotation.reject, approve stays under sales.quotation.approve. An
// unknown quotation still answers 303 (redirect with an error flash) once
// the permission check passes.
func TestQuotationRoutesEnforceDeclaredPermissions(t *testing.T) {
	cases := []struct {
		name   string
		target string
		perms  []string
		want   int
	}{
		{"reject with approve only", "/quotations/99/reject", []string{shared.PermQuotationApprove}, http.StatusForbidden},
		{"reject with edit only", "/quotations/99/reject", []string{shared.PermSalesOrderEdit}, http.StatusForbidden},
		{"reject with reject", "/quotations/99/reject", []string{shared.PermQuotationReject}, http.StatusSeeOther},
		{"approve with approve", "/quotations/99/approve", []string{shared.PermQuotationApprove}, http.StatusSeeOther},
		{"approve with reject only", "/quotations/99/approve", []string{shared.PermQuotationReject}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mountedQuotationRouter(t, tc.perms...).ServeHTTP(rec, sessionRequest(t, http.MethodPost, tc.target, nil, "7", "1"))
			require.Equal(t, tc.want, rec.Code, "POST %s with %v: %s", tc.target, tc.perms, rec.Body.String())
		})
	}
}
