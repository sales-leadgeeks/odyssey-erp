package accounting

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

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/assets"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type fakeDisposer struct {
	calls int
	input fixedassets.DisposeInput
	err   error
}

func (f *fakeDisposer) Dispose(_ context.Context, in fixedassets.DisposeInput) error {
	f.calls++
	f.input = in
	return f.err
}

type stubPerms struct{ perms []string }

func (s stubPerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return s.perms, nil
}

func sessionContext(t *testing.T, userID, companyID string) context.Context {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := shared.NewSessionManager(client, "test", "secret", time.Hour, false)
	sess, err := manager.Load(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	if userID != "" {
		sess.SetUser(userID)
	}
	if companyID != "" {
		sess.Set("company_id", companyID)
	}
	return shared.ContextWithSession(context.Background(), sess)
}

func disposeRequest(ctx context.Context, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/fixed-assets/42/dispose", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req.WithContext(ctx)
}

func TestDisposeFixedAssetHandler(t *testing.T) {
	validForm := func() url.Values {
		return url.Values{"disposal_date": {"2026-03-15"}, "proceeds": {"700.50"}}
	}
	tests := []struct {
		name        string
		user        string
		company     string
		form        url.Values
		disposerErr error
		noDisposer  bool
		wantStatus  int
		wantCalls   int
		wantLoc     string
	}{
		{name: "success redirects", user: "7", company: "3", form: validForm(), wantStatus: http.StatusSeeOther, wantCalls: 1, wantLoc: "/accounting/fixed-assets"},
		{name: "missing company", user: "7", company: "", form: validForm(), wantStatus: http.StatusBadRequest},
		{name: "missing actor", user: "", company: "3", form: validForm(), wantStatus: http.StatusBadRequest},
		{name: "bad date", user: "7", company: "3", form: url.Values{"disposal_date": {"15/03/2026"}, "proceeds": {"1"}}, wantStatus: http.StatusBadRequest},
		{name: "bad proceeds", user: "7", company: "3", form: url.Values{"disposal_date": {"2026-03-15"}, "proceeds": {"700.005"}}, wantStatus: http.StatusBadRequest},
		{name: "negative proceeds", user: "7", company: "3", form: url.Values{"disposal_date": {"2026-03-15"}, "proceeds": {"-1"}}, wantStatus: http.StatusBadRequest},
		{name: "no disposer", user: "7", company: "3", form: validForm(), noDisposer: true, wantStatus: http.StatusServiceUnavailable},
		{name: "asset not found", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrAssetNotFound, wantStatus: http.StatusNotFound, wantCalls: 1},
		{name: "already disposed", user: "7", company: "3", form: validForm(), disposerErr: fmt.Errorf("wrap: %w", fixedassets.ErrAlreadyDisposed), wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "source already linked", user: "7", company: "3", form: validForm(), disposerErr: accountingshared.ErrSourceAlreadyLinked, wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "period locked", user: "7", company: "3", form: validForm(), disposerErr: accountingshared.ErrPeriodLocked, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "no open period", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrNoOpenPeriod, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "invalid date for asset", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrInvalidDisposalDate, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "cash account missing", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrCashAccountRequired, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "gain account missing", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrGainAccountRequired, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "loss account missing", user: "7", company: "3", form: validForm(), disposerErr: fixedassets.ErrLossAccountRequired, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "unexpected error", user: "7", company: "3", form: validForm(), disposerErr: errors.New("boom"), wantStatus: http.StatusInternalServerError, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil, nil, nil)
			fake := &fakeDisposer{err: tt.disposerErr}
			if !tt.noDisposer {
				h.SetAssetDisposer(fake)
			}
			h.SetLedgerMutationGuard(func(next http.Handler) http.Handler { return next })
			router := chi.NewRouter()
			h.MountRoutes(router)

			// company and actor come from the session; forged form values are ignored.
			form := tt.form
			form.Set("company_id", "999")
			form.Set("actor_id", "999")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, disposeRequest(sessionContext(t, tt.user, tt.company), form))

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", w.Code, tt.wantStatus, w.Body.String())
			}
			if fake.calls != tt.wantCalls {
				t.Fatalf("disposer calls = %d, want %d", fake.calls, tt.wantCalls)
			}
			if tt.wantLoc != "" && w.Header().Get("Location") != tt.wantLoc {
				t.Fatalf("Location = %q, want %q", w.Header().Get("Location"), tt.wantLoc)
			}
			if tt.wantCalls == 1 {
				in := fake.input
				if in.CompanyID != 3 || in.ActorID != 7 || in.AssetID != 42 || in.ProceedsCents != 70050 ||
					!in.Date.Equal(time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("disposer input = %+v", in)
				}
			}
		})
	}
}

func TestDisposeFixedAssetRoutedPermission(t *testing.T) {
	newRouter := func(perms []string) (*chi.Mux, *fakeDisposer) {
		h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil, nil, nil)
		fake := &fakeDisposer{}
		h.SetAssetDisposer(fake)
		mw := rbac.Middleware{Service: stubPerms{perms: perms}}
		router := chi.NewRouter()
		h.MountRoutes(router)
		h.SetLedgerMutationGuard(mw.RequireAny(shared.PermFinanceGLEdit))
		return router, fake
	}
	form := url.Values{"disposal_date": {"2026-03-15"}, "proceeds": {"0"}}

	t.Run("without finance.gl.edit is 403 and disposer untouched", func(t *testing.T) {
		router, fake := newRouter([]string{shared.PermFinanceGLView})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, disposeRequest(sessionContext(t, "7", "3"), form))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", w.Code)
		}
		if fake.calls != 0 {
			t.Fatalf("disposer called %d times", fake.calls)
		}
	})
	t.Run("with finance.gl.edit reaches the disposer", func(t *testing.T) {
		router, fake := newRouter([]string{shared.PermFinanceGLEdit})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, disposeRequest(sessionContext(t, "7", "3"), form))
		if w.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want 303", w.Code)
		}
		if fake.calls != 1 {
			t.Fatalf("disposer called %d times, want 1", fake.calls)
		}
	})
}

func TestFixedAssetsTemplateRenders(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	list := []assets.Asset{
		{ID: 1, Number: "FA-1", Name: "Laptop", Category: "Equipment", AcquisitionCost: 1000.10, AccumulatedDep: 333.37, Status: "ACTIVE"},
		{ID: 2, Number: "FA-2", Name: "Truck", Category: "Vehicles", AcquisitionCost: 500, AccumulatedDep: 500, Status: "FULLY_DEPRECIATED"},
		{ID: 3, Number: "FA-3", Name: "Old", Category: "Equipment", AcquisitionCost: 10, AccumulatedDep: 5, Status: "DISPOSED"},
	}
	w := httptest.NewRecorder()
	data := view.TemplateData{Title: "Fixed assets", Data: map[string]any{"Currency": "IDR", "Assets": list}}
	if err := engine.Render(w, "pages/finance/fixed_assets.html", data); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := w.Body.String()
	for _, want := range []string{"FA-1", "/accounting/fixed-assets/1/dispose", "/accounting/fixed-assets/2/dispose", `step="0.01"`} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered page missing %q", want)
		}
	}
	if strings.Contains(body, "/accounting/fixed-assets/3/dispose") {
		t.Error("disposed asset must not offer a dispose form")
	}
}
