package dashboard

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type serviceStub struct {
	kpis       *KPIData
	activities []RecentActivity
	err        error

	companyID, userID int64
	access            Access
}

func (s *serviceStub) GetKPIs(_ context.Context, companyID int64, access Access) (*KPIData, error) {
	s.companyID, s.access = companyID, access
	return s.kpis, s.err
}

func (s *serviceStub) GetRecentActivity(_ context.Context, userID int64, _ int) ([]RecentActivity, error) {
	s.userID = userID
	return s.activities, s.err
}

type grants struct {
	names []string
	err   error
}

func (g grants) Granted(*http.Request) ([]string, error) { return g.names, g.err }

func serve(svc *serviceStub, g grants, path string, signedIn bool) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), svc, g).MountRoutes(router)
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if signedIn {
		sess := &shared.Session{}
		sess.SetUser("42")
		sess.Set("company_id", "7")
		r = r.WithContext(shared.ContextWithSession(r.Context(), sess))
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestKPIsUseTheSessionCompanyAndPermissions(t *testing.T) {
	open := 4
	svc := &serviceStub{kpis: &KPIData{OpenSalesOrders: &open}}
	w := serve(svc, grants{names: []string{shared.PermSalesOrderView, shared.PermInventoryView}}, "/api/dashboard/kpis", true)
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"open_sales_orders":4}`, w.Body.String(), "figures outside the caller's permissions are absent")
	require.EqualValues(t, 7, svc.companyID)
	require.Equal(t, Access{SalesOrders: true, Inventory: true}, svc.access)
}

func TestActivityIsTheCallersOwn(t *testing.T) {
	svc := &serviceStub{activities: []RecentActivity{{At: time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC), Action: "CREATE", Entity: "sales_order", EntityID: "1"}}}
	w := serve(svc, grants{}, "/api/dashboard/activity", true)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"entity":"sales_order"`)
	require.EqualValues(t, 42, svc.userID)
}

func TestDashboardFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		path     string
		svcErr   error
		grantErr error
		signedIn bool
		status   int
	}{
		"kpis without identity":     {path: "/api/dashboard/kpis", status: http.StatusForbidden},
		"activity without identity": {path: "/api/dashboard/activity", status: http.StatusForbidden},
		"kpis query failure":        {path: "/api/dashboard/kpis", svcErr: errors.New("boom"), signedIn: true, status: http.StatusInternalServerError},
		"activity query failure":    {path: "/api/dashboard/activity", svcErr: errors.New("boom"), signedIn: true, status: http.StatusInternalServerError},
		"permission lookup failure": {path: "/api/dashboard/kpis", grantErr: errors.New("boom"), signedIn: true, status: http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			w := serve(&serviceStub{err: tc.svcErr}, grants{err: tc.grantErr}, tc.path, tc.signedIn)
			require.Equal(t, tc.status, w.Code)
			require.NotContains(t, w.Body.String(), "boom")
		})
	}
}
