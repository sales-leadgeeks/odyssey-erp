package journals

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

	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type fakeJournalService struct {
	err          error
	entry        JournalEntry
	voidCalls    []VoidInput
	reverseCalls []ReverseInput
	getCalls     int
}

func (*fakeJournalService) Unassigned(context.Context) (int64, error) { return 2, nil }

func (f *fakeJournalService) List(context.Context, int64, ListFilter) ([]JournalEntry, error) {
	return nil, nil
}

func (f *fakeJournalService) PostJournal(context.Context, PostingInput) (JournalEntry, error) {
	return JournalEntry{}, errors.New("not used")
}

func (f *fakeJournalService) Get(_ context.Context, _, _ int64) (JournalEntry, error) {
	f.getCalls++
	return f.entry, f.err
}

func (f *fakeJournalService) VoidJournal(_ context.Context, in VoidInput) (JournalEntry, error) {
	f.voidCalls = append(f.voidCalls, in)
	if f.err != nil {
		return JournalEntry{}, f.err
	}
	return JournalEntry{ID: in.EntryID, Status: JournalStatusVoid}, nil
}

func (f *fakeJournalService) ReverseJournal(_ context.Context, in ReverseInput) (JournalEntry, error) {
	f.reverseCalls = append(f.reverseCalls, in)
	if f.err != nil {
		return JournalEntry{}, f.err
	}
	return JournalEntry{ID: 77, Status: JournalStatusPosted}, nil
}

type stubPerms struct{ perms []string }

func (s stubPerms) EffectivePermissions(context.Context, int64) ([]string, error) {
	return s.perms, nil
}

func journalSessionContext(t *testing.T, userID, companyID string) context.Context {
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

func newTestHandler(svc journalService) *Handler {
	return &Handler{service: svc, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func actionRequest(ctx context.Context, id, action string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/"+id+"/"+action, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	return req.WithContext(ctx)
}

func TestVoidReverseHandlerStatusMapping(t *testing.T) {
	tests := []struct {
		name       string
		id         string
		user       string
		company    string
		err        error
		blank      bool // blank reason and memo: void must answer 400, reverse is unaffected
		wantStatus int
		wantCalls  int
	}{
		{name: "blank reason", id: "42", user: "7", company: "3", blank: true, wantStatus: http.StatusBadRequest},
		{name: "success", id: "42", user: "7", company: "3", wantStatus: http.StatusSeeOther, wantCalls: 1},
		{name: "bad id", id: "abc", user: "7", company: "3", wantStatus: http.StatusNotFound},
		{name: "zero id", id: "0", user: "7", company: "3", wantStatus: http.StatusNotFound},
		{name: "missing actor", id: "42", user: "", company: "3", wantStatus: http.StatusUnauthorized},
		{name: "missing company", id: "42", user: "7", company: "", wantStatus: http.StatusForbidden},
		{name: "not found or foreign company", id: "42", user: "7", company: "3", err: accountingshared.ErrJournalNotFound, wantStatus: http.StatusNotFound, wantCalls: 1},
		{name: "invalid status", id: "42", user: "7", company: "3", err: accountingshared.ErrInvalidStatus, wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "already reversed", id: "42", user: "7", company: "3", err: accountingshared.ErrAlreadyReversed, wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "invalid source", id: "42", user: "7", company: "3", err: accountingshared.ErrInvalidSource, wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "concurrent update wrapped", id: "42", user: "7", company: "3", err: fmt.Errorf("%w (sqlstate 40001)", accountingshared.ErrConcurrentUpdate), wantStatus: http.StatusConflict, wantCalls: 1},
		{name: "period locked", id: "42", user: "7", company: "3", err: accountingshared.ErrPeriodLocked, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "invalid period", id: "42", user: "7", company: "3", err: accountingshared.ErrInvalidPeriod, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "date out of range", id: "42", user: "7", company: "3", err: accountingshared.ErrDateOutOfRange, wantStatus: http.StatusBadRequest, wantCalls: 1},
		{name: "unexpected", id: "42", user: "7", company: "3", err: errors.New("boom"), wantStatus: http.StatusInternalServerError, wantCalls: 1},
	}
	for _, action := range []string{"void", "reverse"} {
		for _, tt := range tests {
			t.Run(action+"/"+tt.name, func(t *testing.T) {
				if tt.blank && action == "reverse" {
					tt.wantStatus, tt.wantCalls = http.StatusSeeOther, 1
				}
				svc := &fakeJournalService{err: tt.err}
				h := newTestHandler(svc)
				// Forged form values for company, actor and override must be ignored.
				form := url.Values{"reason": {" typo "}, "memo": {" fix "}, "company_id": {"999"}, "actor_id": {"999"}, "override": {"true"}}
				if tt.blank {
					form.Set("reason", "  \t ")
					form.Set("memo", " fix ")
				}
				req := actionRequest(journalSessionContext(t, tt.user, tt.company), tt.id, action, form)
				w := httptest.NewRecorder()
				if action == "void" {
					h.Void(w, req)
				} else {
					h.Reverse(w, req)
				}
				if w.Code != tt.wantStatus {
					t.Fatalf("status = %d, want %d (body %q)", w.Code, tt.wantStatus, w.Body.String())
				}
				calls := len(svc.voidCalls) + len(svc.reverseCalls)
				if calls != tt.wantCalls {
					t.Fatalf("service calls = %d, want %d", calls, tt.wantCalls)
				}
				if tt.wantStatus == http.StatusInternalServerError && strings.Contains(w.Body.String(), "boom") {
					t.Fatalf("internal error leaked: %q", w.Body.String())
				}
				if action == "void" && len(svc.voidCalls) == 1 {
					in := svc.voidCalls[0]
					if in.EntryID != 42 || in.CompanyID != 3 || in.ActorID != 7 || in.Reason != "typo" {
						t.Fatalf("void input = %+v", in)
					}
				}
				if action == "reverse" && len(svc.reverseCalls) == 1 {
					in := svc.reverseCalls[0]
					if in.EntryID != 42 || in.CompanyID != 3 || in.ActorID != 7 || in.Memo != "fix" || in.Override || in.TargetDate != nil {
						t.Fatalf("reverse input = %+v", in)
					}
				}
				if tt.wantStatus == http.StatusSeeOther {
					want := "/accounting/journals/42"
					if action == "reverse" {
						want = "/accounting/journals/77"
					}
					if got := w.Header().Get("Location"); got != want {
						t.Fatalf("Location = %q, want %q", got, want)
					}
				}
			})
		}
	}
}

func TestShowHandlerStatus(t *testing.T) {
	tests := []struct {
		name       string
		id         string
		company    string
		err        error
		wantStatus int
	}{
		{name: "missing company", id: "42", company: "", wantStatus: http.StatusForbidden},
		{name: "bad id", id: "x", company: "3", wantStatus: http.StatusNotFound},
		{name: "not found or foreign company", id: "42", company: "3", err: accountingshared.ErrJournalNotFound, wantStatus: http.StatusNotFound},
		{name: "unexpected", id: "42", company: "3", err: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(&fakeJournalService{err: tt.err})
			req := httptest.NewRequest(http.MethodGet, "/"+tt.id, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", tt.id)
			ctx := context.WithValue(journalSessionContext(t, "7", tt.company), chi.RouteCtxKey, rctx)
			w := httptest.NewRecorder()
			h.Show(w, req.WithContext(ctx))
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
		})
	}
}

func TestVoidReverseRoutedPermission(t *testing.T) {
	newRouter := func(guard func(http.Handler) http.Handler) (*chi.Mux, *fakeJournalService) {
		svc := &fakeJournalService{}
		h := newTestHandler(svc)
		router := chi.NewRouter()
		h.MountRoutes(router, guard)
		return router, svc
	}
	post := func(t *testing.T, router http.Handler, path string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"reason": {"x"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(journalSessionContext(t, "7", "3")))
		return w.Code
	}
	for _, path := range []string{"/42/void", "/42/reverse"} {
		t.Run("without finance.gl.edit is 403"+path, func(t *testing.T) {
			mw := rbac.Middleware{Service: stubPerms{perms: []string{shared.PermFinanceGLView}}}
			router, svc := newRouter(mw.RequireAny(shared.PermFinanceGLEdit))
			if code := post(t, router, path); code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", code)
			}
			if len(svc.voidCalls)+len(svc.reverseCalls) != 0 {
				t.Fatal("service reached without finance.gl.edit")
			}
		})
		t.Run("with finance.gl.edit reaches the service"+path, func(t *testing.T) {
			mw := rbac.Middleware{Service: stubPerms{perms: []string{shared.PermFinanceGLEdit}}}
			router, svc := newRouter(mw.RequireAny(shared.PermFinanceGLEdit))
			if code := post(t, router, path); code != http.StatusSeeOther {
				t.Fatalf("status = %d, want 303", code)
			}
			if len(svc.voidCalls)+len(svc.reverseCalls) != 1 {
				t.Fatal("service not reached with finance.gl.edit")
			}
		})
		t.Run("no guard fails closed"+path, func(t *testing.T) {
			router, svc := newRouter(nil)
			if code := post(t, router, path); code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", code)
			}
			if len(svc.voidCalls)+len(svc.reverseCalls) != 0 {
				t.Fatal("service reached without a guard")
			}
		})
	}
}

func TestJournalDetailTemplateRenders(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	dept, center := int64(5), int64(9)
	entry := func(module string, status JournalStatus) JournalEntry {
		return JournalEntry{
			ID: 42, Number: 1001, PeriodID: 3, Date: time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC),
			SourceModule: module, Memo: "Accrual", Status: status,
			Lines: []JournalLine{
				{AccountID: 11, Debit: 150.5, DepartmentID: &dept, CostCenterID: &center},
				{AccountID: 22, Credit: 150.5},
			},
		}
	}
	render := func(t *testing.T, e JournalEntry) string {
		t.Helper()
		svc := &fakeJournalService{entry: e}
		h := newTestHandler(svc)
		h.templates = engine
		req := httptest.NewRequest(http.MethodGet, "/42", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", "42")
		ctx := context.WithValue(journalSessionContext(t, "7", "3"), chi.RouteCtxKey, rctx)
		shared.SessionFromContext(ctx).Set(shared.CSRFSessionKey, "tok-123")
		w := httptest.NewRecorder()
		h.Show(w, req.WithContext(ctx))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body %q", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const note = "Reversal entries cannot be voided or reversed."

	t.Run("posted manual entry shows both forms", func(t *testing.T) {
		body := render(t, entry("MANUAL", JournalStatusPosted))
		for _, want := range []string{"Journal entry #1001", "Accrual", "#11", "#5", "#9", `action="/accounting/journals/42/void"`, `action="/accounting/journals/42/reverse"`, `name="csrf_token" value="tok-123"`, `name="reason"`, `name="memo"`} {
			if !strings.Contains(body, want) {
				t.Errorf("rendered page missing %q", want)
			}
		}
		if strings.Contains(body, note) {
			t.Error("unexpected reversal note")
		}
	})
	t.Run("reversal entry shows the note and no forms", func(t *testing.T) {
		body := render(t, entry("MANUAL:REVERSAL", JournalStatusPosted))
		if !strings.Contains(body, note) {
			t.Error("missing reversal note")
		}
		if strings.Contains(body, "/42/void") || strings.Contains(body, "/42/reverse") {
			t.Error("reversal entry must not offer void or reverse forms")
		}
	})
	t.Run("void and non-manual entries show no forms", func(t *testing.T) {
		for _, e := range []JournalEntry{entry("MANUAL", JournalStatusVoid), entry("AR", JournalStatusPosted)} {
			body := render(t, e)
			if strings.Contains(body, "/42/void") || strings.Contains(body, "/42/reverse") || strings.Contains(body, note) {
				t.Errorf("entry %s/%s must show no forms and no reversal note", e.SourceModule, e.Status)
			}
		}
	})
}
