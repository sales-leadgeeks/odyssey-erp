package cmmshttp

import (
	"context"
	"errors"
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

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func TestRoutesRequireAuthenticatedPermission(t *testing.T) {
	router := chi.NewRouter()
	h := NewHandler(nil, nil, nil, nil, rbac.Middleware{}, nil)
	router.Route("/cmms", h.MountRoutes)

	routes := []struct{ method, path string }{
		{http.MethodGet, "/cmms/work-orders/"},
		{http.MethodGet, "/cmms/assets/"},
		{http.MethodGet, "/cmms/pm-schedules/"},
		{http.MethodGet, "/cmms/spare-parts/"},
		{http.MethodGet, "/cmms/iot/sensors"},
		{http.MethodPost, "/cmms/work-orders/1/status"},
		{http.MethodPost, "/cmms/work-orders/1/complete"},
		{http.MethodPost, "/cmms/work-orders/1/close"},
		{http.MethodGet, "/cmms/assets/1/meter-readings"},
		{http.MethodPost, "/cmms/assets/1/meter-readings"},
		{http.MethodPost, "/cmms/work-orders/1/spare-parts"},
		{http.MethodPost, "/cmms/work-order-spare-parts/1/issue"},
		{http.MethodPost, "/cmms/pm-schedules/run-due"},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(route.method, route.path, nil))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusForbidden)
			}
		})
	}
}

// A user holding only the view permissions reaches the CMMS pages but none
// of the write routes.
func TestWriteRoutesRequireWritePermission(t *testing.T) {
	router := chi.NewRouter()
	router.Use(middleware.Recoverer)
	view := staticPerms{shared.PermCMMSWorkOrderView, shared.PermCMMSAssetView, shared.PermCMMSPlanView}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), cmms.NewService(nil), nil, nil, rbac.Middleware{Service: view}, nil)
	router.Route("/cmms", h.MountRoutes)

	for _, path := range []string{
		"/cmms/work-orders/1/status",
		"/cmms/work-orders/1/complete",
		"/cmms/work-orders/1/close",
		"/cmms/assets/1/meter-readings",
		"/cmms/work-orders/1/spare-parts",
		"/cmms/work-order-spare-parts/1/issue",
		"/cmms/pm-schedules/run-due",
		"/cmms/iot/sensors",
		"/cmms/iot/readings",
		"/cmms/predictive/models",
		"/cmms/predictive/evaluate",
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, cmmsRequestWithSession(t, http.MethodPost, path, "7", "3"))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusForbidden)
			}
		})
	}
}

// The IoT and predictive write routes open for the manage permissions. The
// nil-repo service answers 500 (recovered) or 400 once the gate lets the
// request through; anything but 403 proves the gate opened.
func TestWriteRoutesAllowManagePermission(t *testing.T) {
	router := chi.NewRouter()
	router.Use(middleware.Recoverer)
	manage := staticPerms{shared.PermCMMSAssetManage, shared.PermCMMSPlanManage}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), cmms.NewService(nil), nil, nil, rbac.Middleware{Service: manage}, nil)
	router.Route("/cmms", h.MountRoutes)

	for _, path := range []string{
		"/cmms/iot/sensors",
		"/cmms/iot/readings",
		"/cmms/predictive/models",
		"/cmms/predictive/evaluate",
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, cmmsRequestWithSession(t, http.MethodPost, path, "7", "3"))
			if rec.Code == http.StatusForbidden {
				t.Fatalf("status=%d, manage permission was refused", rec.Code)
			}
		})
	}
}

type staticPerms []string

func (p staticPerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return p, nil
}

func TestCreateWorkOrderRedirectsForInvalidInput(t *testing.T) {
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), cmms.NewService(nil), nil, nil, rbac.Middleware{}, nil)
	req := cmmsRequestWithSession(t, http.MethodPost, "/cmms/work-orders/", "7", "3")
	rec := httptest.NewRecorder()

	h.createWorkOrder(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusSeeOther)
	}
	if got := rec.Header().Get("Location"); got != "/cmms/work-orders/new" {
		t.Fatalf("redirect=%q", got)
	}
}

// The by-id pages answer 404 without an active company and never reach the
// service (a nil service would panic).
func TestByIDPagesNotFoundWithoutCompany(t *testing.T) {
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil, rbac.Middleware{}, nil)
	router := chi.NewRouter()
	router.Get("/cmms/work-orders/{id}", h.getWorkOrder)
	router.Get("/cmms/assets/{id}", h.getAsset)
	router.Get("/cmms/assets/{id}/meter-readings", h.listMeterReadings)
	router.Get("/cmms/pm-schedules/{id}", h.getPMSchedule)
	for _, path := range []string{"/cmms/work-orders/1", "/cmms/assets/1", "/cmms/assets/1/meter-readings", "/cmms/pm-schedules/1"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, cmmsRequestWithSession(t, http.MethodGet, path, "7", ""))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusNotFound)
			}
		})
	}
}

// pmScheduleRepo answers GetPMSchedule with a fixed error and records the
// company it was asked for.
type pmScheduleRepo struct {
	*cmms.Repository
	err       error
	companyID int64
}

func (r *pmScheduleRepo) GetPMSchedule(_ context.Context, _ int64, companyID int64) (cmms.PreventiveMaintenanceSchedule, error) {
	r.companyID = companyID
	return cmms.PreventiveMaintenanceSchedule{}, r.err
}

// getPMSchedule passes the active company and maps only
// ErrPMScheduleNotFound to 404.
func TestGetPMScheduleMapsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"not found", cmms.ErrPMScheduleNotFound, http.StatusNotFound},
		{"other error", errors.New("db down"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &pmScheduleRepo{err: tc.err}
			h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), cmms.NewService(repo), nil, nil, rbac.Middleware{}, nil)
			router := chi.NewRouter()
			router.Get("/cmms/pm-schedules/{id}", h.getPMSchedule)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, cmmsRequestWithSession(t, http.MethodGet, "/cmms/pm-schedules/5", "7", "3"))
			if rec.Code != tc.want {
				t.Fatalf("status=%d want %d", rec.Code, tc.want)
			}
			if repo.companyID != 3 {
				t.Fatalf("company=%d want 3", repo.companyID)
			}
		})
	}
}

func cmmsRequestWithSession(t *testing.T, method, path, userID, companyID string) *http.Request {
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

// Non-finite or unparsable numbers in the create forms redirect back with a
// danger flash before reaching the service (the nil-repo service would panic).
func TestCreateFormsRejectNonFiniteNumbers(t *testing.T) {
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), cmms.NewService(nil), nil, nil, rbac.Middleware{}, nil)
	tests := []struct {
		name     string
		path     string
		form     url.Values
		handler  http.HandlerFunc
		location string
	}{
		{"work order NaN hours", "/cmms/work-orders/", url.Values{"title": {"Pump"}, "estimated_hours": {"NaN"}}, h.createWorkOrder, "/cmms/work-orders/new"},
		{"work order Inf hours", "/cmms/work-orders/", url.Values{"title": {"Pump"}, "estimated_hours": {"+Inf"}}, h.createWorkOrder, "/cmms/work-orders/new"},
		{"work order unparsable hours", "/cmms/work-orders/", url.Values{"title": {"Pump"}, "estimated_hours": {"two"}}, h.createWorkOrder, "/cmms/work-orders/new"},
		{"spare part NaN unit cost", "/cmms/spare-parts/", url.Values{"code": {"P1"}, "name": {"Seal"}, "unit_cost": {"NaN"}}, h.createSparePart, "/cmms/spare-parts/new"},
		{"spare part Inf min quantity", "/cmms/spare-parts/", url.Values{"code": {"P1"}, "name": {"Seal"}, "min_quantity": {"Inf"}}, h.createSparePart, "/cmms/spare-parts/new"},
		{"spare part unparsable reorder point", "/cmms/spare-parts/", url.Values{"code": {"P1"}, "name": {"Seal"}, "reorder_point": {"x"}}, h.createSparePart, "/cmms/spare-parts/new"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := cmmsRequestWithSession(t, http.MethodPost, tt.path, "7", "3")
			req.Body = io.NopCloser(strings.NewReader(tt.form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()

			tt.handler(rec, req)

			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status=%d want %d", rec.Code, http.StatusSeeOther)
			}
			if got := rec.Header().Get("Location"); got != tt.location {
				t.Fatalf("redirect=%q want %q", got, tt.location)
			}
			flash := shared.SessionFromContext(req.Context()).PopFlash()
			if flash == nil || flash.Kind != "danger" {
				t.Fatalf("flash=%+v want danger", flash)
			}
		})
	}
}
