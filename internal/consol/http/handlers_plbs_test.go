package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type member struct {
	id     int64
	name   string
	amount float64
}

// oneGroup is what a user can choose from.
type oneGroup struct{}

func (oneGroup) Groups(context.Context, []int64, int64) ([]consol.Group, error) {
	return []consol.Group{{ID: 1, Name: "Suite group"}}, nil
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestTemplates(t *testing.T) *view.Engine {
	t.Helper()
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatalf("failed to init templates: %v", err)
	}
	return templates
}

func makeMembersJSON(t *testing.T, members ...member) []byte {
	t.Helper()
	payload := make([]map[string]interface{}, len(members))
	for i, m := range members {
		payload[i] = map[string]interface{}{
			"company_id":    m.id,
			"company_name":  m.name,
			"local_ccy_amt": m.amount,
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal members: %v", err)
	}
	return data
}

type stubPLRepo struct {
	rows             []consol.ConsolBalanceByTypeQueryRow
	groupCurrency    string
	memberCurrencies map[int64]string
	quotes           map[string]fx.Quote
	unmapped         []string
}

func (r *stubPLRepo) ConsolBalancesByType(ctx context.Context, groupID int64, companies []int64, period string) ([]consol.ConsolBalanceByTypeQueryRow, error) {
	out := make([]consol.ConsolBalanceByTypeQueryRow, len(r.rows))
	copy(out, r.rows)
	return out, nil
}

func (r *stubPLRepo) GetGroup(ctx context.Context, groupID int64) (string, string, error) {
	if r.groupCurrency != "" {
		return "Group", r.groupCurrency, nil
	}
	return "Group", "USD", nil
}

func (r *stubPLRepo) MemberCurrencies(ctx context.Context, groupID int64) (map[int64]string, error) {
	if r.memberCurrencies == nil {
		return map[int64]string{1: "USD", 2: "USD"}, nil
	}
	out := make(map[int64]string, len(r.memberCurrencies))
	for id, cur := range r.memberCurrencies {
		out[id] = cur
	}
	return out, nil
}

func (r *stubPLRepo) FxRateForPeriod(ctx context.Context, asOf time.Time, pair string) (fx.Quote, error) {
	if quote, ok := r.quotes[pair]; ok {
		return quote, nil
	}
	return fx.Quote{}, consol.ErrFxRateNotFound
}

type stubBSRepo struct {
	rows             []consol.ConsolBalanceByTypeQueryRow
	groupCurrency    string
	memberCurrencies map[int64]string
	quotes           map[string]fx.Quote
}

func (r *stubBSRepo) ClosingBalances(ctx context.Context, groupID int64, companies []int64, period string) ([]consol.ConsolBalanceByTypeQueryRow, error) {
	out := make([]consol.ConsolBalanceByTypeQueryRow, len(r.rows))
	copy(out, r.rows)
	return out, nil
}

func (r *stubBSRepo) GetGroup(ctx context.Context, groupID int64) (string, string, error) {
	if r.groupCurrency != "" {
		return "Group", r.groupCurrency, nil
	}
	return "Group", "USD", nil
}

func (r *stubBSRepo) MemberCurrencies(ctx context.Context, groupID int64) (map[int64]string, error) {
	if r.memberCurrencies == nil {
		return map[int64]string{1: "USD", 2: "USD"}, nil
	}
	out := make(map[int64]string, len(r.memberCurrencies))
	for id, cur := range r.memberCurrencies {
		out[id] = cur
	}
	return out, nil
}

func (r *stubBSRepo) FxRateForPeriod(ctx context.Context, asOf time.Time, pair string) (fx.Quote, error) {
	if quote, ok := r.quotes[pair]; ok {
		return quote, nil
	}
	return fx.Quote{}, consol.ErrFxRateNotFound
}

func (r *stubPLRepo) Unmapped(context.Context, int64, []int64, string, bool) ([]string, error) {
	return r.unmapped, nil
}

// The balance sheet of the stub lacks an account.
func (r *stubBSRepo) Unmapped(context.Context, int64, []int64, string, bool) ([]string, error) {
	return []string{"Alpha: account 1999 is not mapped"}, nil
}

type permissionReaderStub struct {
	perms map[int64][]string
}

func (s permissionReaderStub) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	return append([]string(nil), s.perms[userID]...), nil
}

func newRBACMiddleware(perms map[int64][]string) rbac.Middleware {
	return rbac.Middleware{Service: permissionReaderStub{perms: perms}}
}

// Without a rate the amounts would be of several currencies: the page asks for it and
// shows none. The figures without translation that it fell back to were wrong.
func TestProfitLossAsksForAMissingRate(t *testing.T) {
	repo := &stubPLRepo{
		rows: []consol.ConsolBalanceByTypeQueryRow{
			{
				GroupAccountID:   1,
				GroupAccountCode: "4000",
				GroupAccountName: "Revenue",
				AccountType:      "REVENUE",
				LocalAmount:      -500,
				MembersJSON:      makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500}),
			},
		},
		groupCurrency: "USD",
		memberCurrencies: map[int64]string{
			1: "IDR",
		},
		quotes: map[string]fx.Quote{},
	}
	service := consol.NewProfitLossService(repo)
	templates := newTestTemplates(t)
	handler, err := NewProfitLossHandler(newTestLogger(), service, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	if err != nil {
		t.Fatalf("failed to init handler: %v", err)
	}
	handler.groups = oneGroup{}
	req := httptest.NewRequest(http.MethodGet, "/finance/consol/pl?group=1&period=2024-01&fx=on", nil)
	rr := httptest.NewRecorder()
	handler.HandleGet(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", rr.Code)
	}
	page := rr.Body.String()
	if !strings.Contains(page, "The rates IDRUSD for 2024-01 are missing") || strings.Contains(page, "500.00") {
		t.Fatalf("page = %s", page)
	}
	if strings.Contains(page, "Net Income") || !strings.Contains(page, `value="2024-01"`) || !strings.Contains(page, `value="1" selected`) {
		t.Fatalf("the page shows figures, or lost what was asked for: %s", page)
	}
	rr = httptest.NewRecorder()
	handler.HandleExportCSV(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "IDRUSD") {
		t.Fatalf("export: %d %s", rr.Code, rr.Body.String())
	}
}

func TestProfitLossCSVExportWarningHeaderAndMime(t *testing.T) {
	repo := &stubPLRepo{
		rows: []consol.ConsolBalanceByTypeQueryRow{
			{
				GroupAccountID:   1,
				GroupAccountCode: "4000",
				GroupAccountName: "Revenue",
				AccountType:      "REVENUE",
				LocalAmount:      -500,
				MembersJSON:      makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500}),
			},
		},
		unmapped: []string{"Alpha: account 5999 is not mapped"},
	}
	service := consol.NewProfitLossService(repo)
	templates := newTestTemplates(t)
	handler, err := NewProfitLossHandler(newTestLogger(), service, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	if err != nil {
		t.Fatalf("failed to init handler: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/finance/consol/pl/export.csv?group=1&period=2024-01", nil)
	rr := httptest.NewRecorder()
	handler.HandleExportCSV(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", rr.Code)
	}
	if got := rr.Header().Get("Content-Type"); got != "text/csv" {
		t.Fatalf("expected text/csv got %s", got)
	}
	if rr.Body.Len() == 0 {
		t.Fatalf("expected CSV body")
	}
	if warn := rr.Header().Get("X-Consol-Warning"); !strings.Contains(warn, "5999 is not mapped") {
		t.Fatalf("expected warning header, got %q", warn)
	}
}

func TestProfitLossExportRequiresPermission(t *testing.T) {
	repo := &stubPLRepo{
		rows: []consol.ConsolBalanceByTypeQueryRow{
			{
				GroupAccountID:   1,
				GroupAccountCode: "4000",
				GroupAccountName: "Revenue",
				AccountType:      "REVENUE",
				LocalAmount:      -500,
				MembersJSON:      makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500}),
			},
		},
	}
	service := consol.NewProfitLossService(repo)
	templates := newTestTemplates(t)

	tests := []struct {
		name        string
		permissions map[int64][]string
		wantStatus  int
	}{
		{
			name: "denied without export permission",
			permissions: map[int64][]string{
				1: {shared.PermFinanceConsolView},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "allowed with export permission",
			permissions: map[int64][]string{
				1: {shared.PermFinanceConsolView, shared.PermFinanceConsolExport},
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewProfitLossHandler(newTestLogger(), service, templates, shared.NewCSRFManager("secret"), nil, newRBACMiddleware(tc.permissions), nil)
			if err != nil {
				t.Fatalf("failed to init handler: %v", err)
			}
			router := chi.NewRouter()
			handler.MountRoutes(router)
			req := httptest.NewRequest(http.MethodGet, "/finance/consol/pl/export.csv?group=1&period=2024-01&fx=off", nil)
			sess := &shared.Session{ID: "sess"}
			sess.SetUser("1")
			req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d", tc.wantStatus, rr.Code)
			}
			if tc.wantStatus == http.StatusOK {
				if got := rr.Header().Get("Content-Type"); got != "text/csv" {
					t.Fatalf("expected text/csv got %s", got)
				}
			}
		})
	}
}

func TestProfitLossExportRateLimit(t *testing.T) {
	repo := &stubPLRepo{
		rows: []consol.ConsolBalanceByTypeQueryRow{
			{
				GroupAccountID:   1,
				GroupAccountCode: "4000",
				GroupAccountName: "Revenue",
				AccountType:      "REVENUE",
				LocalAmount:      -500,
				MembersJSON:      makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500}),
			},
		},
	}
	service := consol.NewProfitLossService(repo)
	templates := newTestTemplates(t)
	permissions := map[int64][]string{
		1: {shared.PermFinanceConsolView, shared.PermFinanceConsolExport},
	}
	handler, err := NewProfitLossHandler(newTestLogger(), service, templates, shared.NewCSRFManager("secret"), nil, newRBACMiddleware(permissions), nil)
	if err != nil {
		t.Fatalf("failed to init handler: %v", err)
	}
	router := chi.NewRouter()
	handler.MountRoutes(router)

	for i := 0; i < 11; i++ {
		req := httptest.NewRequest(http.MethodGet, "/finance/consol/pl/export.csv?group=1&period=2024-01&fx=off", nil)
		sess := &shared.Session{ID: fmt.Sprintf("sess-%d", i)}
		sess.SetUser("1")
		req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if i < 10 {
			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200 on request %d got %d", i+1, rr.Code)
			}
		} else {
			if rr.Code != http.StatusTooManyRequests {
				t.Fatalf("expected 429 on rate limited request, got %d", rr.Code)
			}
		}
	}
}

func TestProfitLossExportPDFUnavailable(t *testing.T) {
	repo := &stubPLRepo{
		rows: []consol.ConsolBalanceByTypeQueryRow{
			{
				GroupAccountID:   1,
				GroupAccountCode: "4000",
				GroupAccountName: "Revenue",
				AccountType:      "REVENUE",
				LocalAmount:      -500,
				MembersJSON:      makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500}),
			},
		},
	}
	service := consol.NewProfitLossService(repo)
	templates := newTestTemplates(t)
	permissions := map[int64][]string{
		1: {shared.PermFinanceConsolView, shared.PermFinanceConsolExport},
	}
	handler, err := NewProfitLossHandler(newTestLogger(), service, templates, shared.NewCSRFManager("secret"), nil, newRBACMiddleware(permissions), nil)
	if err != nil {
		t.Fatalf("failed to init handler: %v", err)
	}
	router := chi.NewRouter()
	handler.MountRoutes(router)

	req := httptest.NewRequest(http.MethodGet, "/finance/consol/pl/pdf?group=1&period=2024-01&fx=off", nil)
	sess := &shared.Session{ID: "sess"}
	sess.SetUser("1")
	req = req.WithContext(shared.ContextWithSession(req.Context(), sess))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when PDF exporter unavailable, got %d", rr.Code)
	}
}

// cash and payables of two companies.
func balancedBooks(t *testing.T) *stubBSRepo {
	return &stubBSRepo{rows: []consol.ConsolBalanceByTypeQueryRow{
		{GroupAccountCode: "1000", GroupAccountName: "Cash", AccountType: "ASSET", MembersJSON: makeMembersJSON(t, member{id: 1, name: "Alpha", amount: 1000}, member{id: 2, name: "Beta", amount: 7})},
		{GroupAccountCode: "2000", GroupAccountName: "Payables", AccountType: "LIABILITY", MembersJSON: makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -1000}, member{id: 2, name: "Beta", amount: -7})},
	}}
}

// TestBalanceSheetPage shows what the books say now, and exports what it shows.
func TestBalanceSheetPage(t *testing.T) {
	repo := balancedBooks(t)
	handler, err := NewBalanceSheetHandler(newTestLogger(), consol.NewBalanceSheetService(repo), newTestTemplates(t), shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.groups = oneGroup{}
	page := func(query string) string {
		rr := httptest.NewRecorder()
		handler.HandleGet(rr, httptest.NewRequest(http.MethodGet, "/finance/consol/bs?"+query, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d", rr.Code)
		}
		return rr.Body.String()
	}
	if body := page("group=1&period=2024-01"); !strings.Contains(body, "1.007,00") || !strings.Contains(body, "Beta") {
		t.Errorf("both companies: %s", body)
	}
	body := page("group=1&period=2024-01&entities=1")
	for _, want := range []string{"1.000,00", `id="entities" name="entities" class="form-input" value="1"`, "bs/export.csv?group=1&period=2024-01&entities=1", "bs/pdf?group=1&period=2024-01&entities=1"} {
		if !strings.Contains(strings.Join(strings.Fields(body), " "), want) {
			t.Errorf("one company lacks %s", want)
		}
	}
	if strings.Contains(body, "Beta") {
		t.Error("the other company is shown")
	}
	repo.rows = nil
	if strings.Contains(page("group=1&period=2024-01"), "1.007,00") {
		t.Error("the page shows figures of before")
	}
	for query, want := range map[string]string{"group=x&period=2024-01": "Choose a group", "group=1": "Enter a period", "group=1&period=January": "Write the period as 2026-01", "group=1&period=2024-01&entities=x": "Write the entities as numbers"} {
		if body := page(query); !strings.Contains(body, want) || strings.Contains(body, "Balanced") {
			t.Errorf("%s: %s", query, body)
		}
	}
}

func TestWarningsStayOnTheirLine(t *testing.T) {
	repo := &stubPLRepo{unmapped: []string{"Alpha: account 1\r\n=cmd|x"}}
	handler, err := NewProfitLossHandler(newTestLogger(), consol.NewProfitLossService(repo), newTestTemplates(t), shared.NewCSRFManager("secret"), nil, rbac.Middleware{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	handler.HandleExportCSV(rr, httptest.NewRequest(http.MethodGet, "/finance/consol/pl/export.csv?group=1&period=2024-01", nil))
	if !strings.Contains(rr.Body.String(), "# Warnings: Alpha: account 1 =cmd|x\r\n") {
		t.Fatalf("%q", rr.Body.String())
	}
}
