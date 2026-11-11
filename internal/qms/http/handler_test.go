package qmshttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestRoutesRequireAuthenticatedPermission(t *testing.T) {
	router := chi.NewRouter()
	h := NewHandler(nil, nil, nil, nil, rbac.Middleware{}, nil, nil)
	router.Route("/qms", h.MountRoutes)

	for _, path := range []string{"/qms/ncrs/", "/qms/capas/", "/qms/audits/", "/qms/supplier-quality/", "/qms/inspections/", "/qms/complaints/", "/qms/holds/"} {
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

// A NaN quality rating (strconv.ParseFloat accepts "NaN") is refused by the
// validator before the supplier lookup and surfaces as a danger flash naming
// the rule; the nil-repo service would panic if the request reached it.
func TestCreateSupplierQualityRefusesNaNRating(t *testing.T) {
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{}, nil, nil)
	form := url.Values{"supplier_id": {"1"}, "status": {"APPROVED"}, "quality_rating": {"NaN"}, "risk_level": {"LOW"}}
	req := qmsRequestWithSession(t, http.MethodPost, "/qms/supplier-quality/", "7", "3")
	req.Body = io.NopCloser(strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	h.createSupplierQuality(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusSeeOther)
	}
	if got := rec.Header().Get("Location"); got != "/qms/supplier-quality/new" {
		t.Fatalf("redirect=%q", got)
	}
	flash := shared.SessionFromContext(req.Context()).PopFlash()
	if flash == nil || flash.Kind != "danger" {
		t.Fatalf("flash=%+v want danger", flash)
	}
	if !strings.Contains(flash.Message, "rating") {
		t.Fatalf("flash message %q does not name the rating rule", flash.Message)
	}
}

// The JSON routes answer 400 for validation errors and for the SQLSTATEs
// Postgres raises on out-of-range or malformed values, 404 for the listed
// not-found sentinel, and 500 for anything else.
func TestJSONServiceErrorStatus(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"validation", fmt.Errorf("x: %w", &qms.ValidationError{Message: "bad"}), http.StatusBadRequest},
		{"shared validation", shared.ErrValidation, http.StatusBadRequest},
		{"22003", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "22003"}), http.StatusBadRequest},
		{"22P02", &pgconn.PgError{Code: "22P02"}, http.StatusBadRequest},
		{"other SQLSTATE", &pgconn.PgError{Code: "23503"}, http.StatusInternalServerError},
		{"not found", fmt.Errorf("fetch: %w", qms.ErrSPCChartNotFound), http.StatusNotFound},
		{"unknown", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			jsonServiceError(rec, tt.err, qms.ErrSPCChartNotFound)
			if rec.Code != tt.want {
				t.Fatalf("status=%d want %d", rec.Code, tt.want)
			}
		})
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

// POST /qms/holds/{id}/release is gated by qms.hold.manage: refused under
// qms.hold.view alone, open (the nil-repo service then panics into a
// recovered 500) once qms.hold.manage is held. GET /qms/holds/ opens under
// qms.hold.view.
func TestHoldRoutesRequireHoldPermissions(t *testing.T) {
	serve := func(t *testing.T, perms staticPerms, method, path string) int {
		t.Helper()
		router := chi.NewRouter()
		router.Use(middleware.Recoverer)
		h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{Service: perms}, nil, nil)
		router.Route("/qms", h.MountRoutes)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, qmsRequestWithSession(t, method, path, "7", "3"))
		return rec.Code
	}
	if code := serve(t, staticPerms{shared.PermQMSHoldView}, http.MethodPost, "/qms/holds/1/release"); code != http.StatusForbidden {
		t.Fatalf("release under qms.hold.view: status=%d want %d", code, http.StatusForbidden)
	}
	if code := serve(t, staticPerms{shared.PermQMSHoldView, shared.PermQMSHoldManage}, http.MethodPost, "/qms/holds/1/release"); code == http.StatusForbidden {
		t.Fatalf("release under qms.hold.manage: status=%d, the permission was refused", code)
	}
	if code := serve(t, staticPerms{shared.PermQMSHoldManage}, http.MethodPost, "/qms/holds/1/release"); code != http.StatusForbidden {
		t.Fatalf("release without qms.hold.view: status=%d want %d", code, http.StatusForbidden)
	}
	if code := serve(t, staticPerms{shared.PermQMSHoldView}, http.MethodGet, "/qms/holds/"); code == http.StatusForbidden {
		t.Fatalf("list under qms.hold.view: status=%d, the permission was refused", code)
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
		{"/qms/inspections/1/results", shared.PermQMSInspectionExecute},
		{"/qms/spc/charts", shared.PermQMSSpecificationManage},
		{"/qms/spc/data", shared.PermQMSInspectionExecute},
		{"/qms/ate/results", shared.PermQMSInspectionExecute},
		{"/qms/lims/samples", shared.PermQMSInspectionExecute},
		{"/qms/lims/results", shared.PermQMSInspectionExecute},
		{"/qms/holds/1/release", shared.PermQMSHoldManage},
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

// POST /qms/inspections/{id}/results is refused under qms.inspection.view
// and opens under qms.inspection.execute; with an empty form the nil-repo
// service refuses the post by validation (danger flash), so nothing panics.
// Parallel arrays of different lengths, or a non-boolean is_conforming[],
// are a 400 before the service is reached.
func TestInspectionResultsRoute(t *testing.T) {
	serve := func(t *testing.T, perms staticPerms, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		router := chi.NewRouter()
		router.Use(middleware.Recoverer)
		h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), qms.NewService(nil), nil, nil, rbac.Middleware{Service: perms}, nil, nil)
		router.Route("/qms", h.MountRoutes)
		req := qmsRequestWithSession(t, http.MethodPost, "/qms/inspections/1/results", "7", "3")
		req.Body = io.NopCloser(strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	view := staticPerms{shared.PermQMSInspectionView}
	execute := staticPerms{shared.PermQMSInspectionView, shared.PermQMSInspectionExecute}

	if rec := serve(t, view, url.Values{}); rec.Code != http.StatusForbidden {
		t.Fatalf("under qms.inspection.view: status=%d want %d", rec.Code, http.StatusForbidden)
	}
	rec := serve(t, execute, url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("under qms.inspection.execute: status=%d want %d (%s)", rec.Code, http.StatusSeeOther, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/qms/inspections/1" {
		t.Fatalf("redirect=%q", got)
	}

	full := func() url.Values {
		return url.Values{
			"characteristic_name[]": {"diameter", "length"},
			"expected_value[]":      {"10", "20"},
			"actual_value[]":        {"10", "21"},
			"is_conforming[]":       {"true", "false"},
			"notes[]":               {"", ""},
		}
	}
	for _, field := range []string{"characteristic_name[]", "expected_value[]", "actual_value[]", "is_conforming[]", "notes[]"} {
		t.Run("short "+field, func(t *testing.T) {
			form := full()
			form[field] = form[field][:1]
			if rec := serve(t, execute, form); rec.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusBadRequest)
			}
		})
	}
	t.Run("non-boolean is_conforming", func(t *testing.T) {
		form := full()
		form["is_conforming[]"] = []string{"true", "maybe"}
		if rec := serve(t, execute, form); rec.Code != http.StatusBadRequest {
			t.Fatalf("status=%d want %d", rec.Code, http.StatusBadRequest)
		}
	})
}

func TestParseInspectionResultsSkipsBlankRows(t *testing.T) {
	got, err := parseInspectionResults(url.Values{
		"characteristic_name[]": {"diameter", "", "colour"},
		"expected_value[]":      {"10", "", "red"},
		"actual_value[]":        {"10", " ", "blue"},
		"is_conforming[]":       {"true", "true", "false"},
		"notes[]":               {"", "", "faded"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].CharacteristicName != "diameter" || !got[0].IsConforming ||
		got[1].CharacteristicName != "colour" || got[1].IsConforming || got[1].Notes != "faded" {
		t.Fatalf("results=%+v", got)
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
