package orders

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
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// permissionReader grants a fixed permission set (the arPermissionReader
// fake of internal/ar/handler_test.go).
type permissionReader struct{ permissions []string }

func (p permissionReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p.permissions, nil
}

// mountedOrderRouter mounts the real MountRoutes (RBAC included) with a user
// holding exactly perms.
func mountedOrderRouter(t *testing.T, perms ...string) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	custRepo := &customerListRepo{}
	quoteRepo := &mockQuoteRepo{}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewService(newMemoryRepo(), custRepo, quoteRepo), customers.NewService(custRepo), quotations.NewService(quoteRepo, custRepo), nil,
		templates, shared.NewCSRFManager("secret"), rbac.Middleware{Service: permissionReader{permissions: perms}}, nil)
	r := chi.NewRouter()
	h.MountRoutes(r)
	return r
}

// TestOrderRoutesEnforceDeclaredPermissions: confirm, cancel and convert are
// guarded by their own permissions, not by sales.order.edit/create alone.
// An unknown document still answers 303 (redirect with an error flash) once
// the permission check passes.
func TestOrderRoutesEnforceDeclaredPermissions(t *testing.T) {
	cases := []struct {
		name   string
		target string
		perms  []string
		want   int
	}{
		{"confirm with edit only", "/orders/99/confirm", []string{shared.PermSalesOrderEdit}, http.StatusForbidden},
		{"confirm with confirm", "/orders/99/confirm", []string{shared.PermSalesOrderConfirm}, http.StatusSeeOther},
		{"cancel with edit only", "/orders/99/cancel", []string{shared.PermSalesOrderEdit}, http.StatusForbidden},
		{"cancel with cancel", "/orders/99/cancel", []string{shared.PermSalesOrderCancel}, http.StatusSeeOther},
		{"convert with order create only", "/quotations/99/convert", []string{shared.PermSalesOrderCreate}, http.StatusForbidden},
		{"convert with quotation convert only", "/quotations/99/convert", []string{shared.PermQuotationConvert}, http.StatusForbidden},
		{"convert with convert and order create", "/quotations/99/convert", []string{shared.PermQuotationConvert, shared.PermSalesOrderCreate}, http.StatusSeeOther},
		{"email with edit", "/orders/99/email", []string{shared.PermSalesOrderEdit}, http.StatusSeeOther},
		{"email with confirm only", "/orders/99/email", []string{shared.PermSalesOrderConfirm}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mountedOrderRouter(t, tc.perms...).ServeHTTP(rec, sessionRequest(t, http.MethodPost, tc.target, nil, "7", "1"))
			require.Equal(t, tc.want, rec.Code, "POST %s with %v: %s", tc.target, tc.perms, rec.Body.String())
		})
	}
}
