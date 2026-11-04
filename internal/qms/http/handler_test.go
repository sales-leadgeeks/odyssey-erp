package qmshttp

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestRoutesRequireAuthenticatedPermission(t *testing.T) {
	router := chi.NewRouter()
	h := NewHandler(nil, nil, nil, nil, rbac.Middleware{}, nil, nil)
	router.Route("/qms", h.MountRoutes)

	for _, path := range []string{"/qms/ncrs/", "/qms/capas/", "/qms/audits/", "/qms/supplier-quality/", "/qms/inspections/", "/qms/complaints/"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusForbidden)
			}
		})
	}
}

func TestCreateNCRRedirectsForInvalidInput(t *testing.T) {
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{}, nil, nil)
	req := qmsRequestWithSession(t, http.MethodPost, "/qms/ncrs/", "7", "3")
	rec := httptest.NewRecorder()

	h.createNCR(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusSeeOther)
	}
	if got := rec.Header().Get("Location"); got != "/qms/ncrs/new" {
		t.Fatalf("redirect=%q", got)
	}
}

// POST /qms/capas/{id}/verify is gated by qms.capa.verify, not by
// qms.capa.manage. The nil-repo service answers with a validation redirect
// (or a recovered 500) once the gate opens; anything but 403 proves it did.
func TestVerifyCAPARequiresVerifyPermission(t *testing.T) {
	tests := []struct {
		name      string
		perms     staticPerms
		forbidden bool
	}{
		{"manage only", staticPerms{shared.PermQMSCAPAView, shared.PermQMSCAPAManage}, true},
		{"verify", staticPerms{shared.PermQMSCAPAView, shared.PermQMSCAPAVerify}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := chi.NewRouter()
			router.Use(middleware.Recoverer)
			h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{Service: tt.perms}, nil, nil)
			router.Route("/qms", h.MountRoutes)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qmsRequestWithSession(t, http.MethodPost, "/qms/capas/1/verify", "7", "3"))
			if tt.forbidden && rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusForbidden)
			}
			if !tt.forbidden && rec.Code == http.StatusForbidden {
				t.Fatalf("status=%d, verify permission was refused", rec.Code)
			}
		})
	}
}

// qmsViewOnly holds every QMS view permission and nothing else.
var qmsViewOnly = staticPerms{
	shared.PermQMSSpecificationView,
	shared.PermQMSInspectionView,
	shared.PermQMSHoldView,
	shared.PermQMSNCRView,
	shared.PermQMSCAPAView,
	shared.PermQMSAuditView,
	shared.PermQMSComplaintView,
	shared.PermQMSSupplierQualityView,
}

// Every QMS write route is refused under view-only permissions and opens
// under the exact seeded manage/execute code it is documented with in
// docs/architecture/permission-matrix-documents-cmms-qms.md. The nil-repo
// service answers with a validation redirect, a 400 or a recovered 500 once
// the gate opens; anything but 403 proves it did.
func TestWriteRoutesRequireSeededPermission(t *testing.T) {
	tests := []struct {
		path string
		perm string
	}{
		{"/qms/ncrs/", shared.PermQMSNCRCreate},
		{"/qms/ncrs/1/status", shared.PermQMSNCRManage},
		{"/qms/ncrs/1/disposition", shared.PermQMSNCRManage},
		{"/qms/capas/", shared.PermQMSCAPACreate},
		{"/qms/capas/1/status", shared.PermQMSCAPAManage},
		{"/qms/capas/1/verify", shared.PermQMSCAPAVerify},
		{"/qms/audits/", shared.PermQMSAuditManage},
		{"/qms/audits/1/findings", shared.PermQMSAuditManage},
		{"/qms/audits/1/findings/1/calibration", shared.PermQMSAuditManage},
		{"/qms/supplier-quality/", shared.PermQMSSupplierQualityManage},
		{"/qms/inspections/", shared.PermQMSInspectionExecute},
		{"/qms/spc/charts", shared.PermQMSSpecificationManage},
		{"/qms/spc/data", shared.PermQMSInspectionExecute},
		{"/qms/ate/results", shared.PermQMSInspectionExecute},
		{"/qms/lims/samples", shared.PermQMSInspectionExecute},
		{"/qms/lims/results", shared.PermQMSInspectionExecute},
	}
	serve := func(t *testing.T, perms staticPerms, path string) int {
		t.Helper()
		router := chi.NewRouter()
		router.Use(middleware.Recoverer)
		h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{Service: perms}, nil, nil)
		router.Route("/qms", h.MountRoutes)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, qmsRequestWithSession(t, http.MethodPost, path, "7", "3"))
		return rec.Code
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if code := serve(t, qmsViewOnly, tt.path); code != http.StatusForbidden {
				t.Fatalf("view-only: status=%d want %d", code, http.StatusForbidden)
			}
			perms := append(append(staticPerms{}, qmsViewOnly...), tt.perm)
			if code := serve(t, perms, tt.path); code == http.StatusForbidden {
				t.Fatalf("with %s: status=%d, the seeded permission was refused", tt.perm, code)
			}
		})
	}
}

type staticPerms []string

func (p staticPerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p, nil
}

func qmsRequestWithSession(t *testing.T, method, path, userID, companyID string) *http.Request {
	t.Helper()
	manager := shared.NewSessionManager(nil, "session", "secret", time.Hour, false)
	req := httptest.NewRequest(method, path, nil)
	session, err := manager.Load(req.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	session.SetUser(userID)
	session.Set("company_id", companyID)
	return req.WithContext(shared.ContextWithSession(req.Context(), session))
}
