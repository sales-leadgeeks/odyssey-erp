package accounting

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var errScopeRepoStop = errors.New("scope repo: stop after recording")

// scopeRepo records the scope of every balance query. With fail set it
// returns an error so handlers stop before rendering or touching other
// dependencies; otherwise it returns the golden balances.
type scopeRepo struct {
	fail   bool
	calls  int
	scopes []reports.BalanceScope
}

func (r *scopeRepo) record(scope reports.BalanceScope) ([]reports.AccountBalance, error) {
	r.calls++
	r.scopes = append(r.scopes, scope)
	if r.fail {
		return nil, errScopeRepoStop
	}
	return goldenRepo{}.ListBalances(context.Background(), scope)
}

func (r *scopeRepo) List(context.Context, int64) ([]accounts.Account, error) { return nil, nil }
func (r *scopeRepo) ListBalances(_ context.Context, scope reports.BalanceScope) ([]reports.AccountBalance, error) {
	return r.record(scope)
}
func (r *scopeRepo) ListBalancesForPeriod(_ context.Context, scope reports.BalanceScope, _ int, _ time.Month) ([]reports.AccountBalance, error) {
	return r.record(scope)
}
func (r *scopeRepo) ListBalancesForPeriodAndDimensions(_ context.Context, scope reports.BalanceScope, _ int, _ time.Month, _ reports.DimensionFilter) ([]reports.AccountBalance, error) {
	return r.record(scope)
}

func scopeTestHandler(t *testing.T, repo *scopeRepo, engine *view.Engine) *Handler {
	t.Helper()
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, engine, nil, nil, nil)
	h.accountService = accounts.NewService(repo)
	h.now = func() time.Time { return time.Date(2026, time.June, 30, 12, 0, 0, 0, time.UTC) }
	return h
}

type reportHandlerCase struct {
	name    string
	path    string
	handler func(*Handler) http.HandlerFunc
}

func sevenReportHandlers() []reportHandlerCase {
	return []reportHandlerCase{
		{"trial balance", "/accounting/trial-balance", func(h *Handler) http.HandlerFunc { return h.handleTrialBalance }},
		{"balance sheet", "/accounting/balance-sheet", func(h *Handler) http.HandlerFunc { return h.handleBalanceSheet }},
		{"profit and loss", "/accounting/pnl", func(h *Handler) http.HandlerFunc { return h.handleProfitLoss }},
		{"cash flow", "/accounting/cash-flow", func(h *Handler) http.HandlerFunc { return h.handleCashFlow }},
		{"budget", "/accounting/budget", func(h *Handler) http.HandlerFunc { return h.handleBudget }},
		{"profit and loss excel", "/accounting/pnl/export.xlsx", func(h *Handler) http.HandlerFunc { return h.handleProfitLossExcel }},
		{"budget excel", "/accounting/budget/export.xlsx", func(h *Handler) http.HandlerFunc { return h.handleBudgetExcel }},
	}
}

// TestReportHandlersScopeToSessionCompany: every report handler passes the
// session company, ignores a company_id query or form value, and fails closed
// with 403 before any query when there is no positive session company.
func TestReportHandlersScopeToSessionCompany(t *testing.T) {
	sessions := []struct {
		name       string
		ctx        func(t *testing.T) context.Context
		wantStatus int
		wantCo     int64
	}{
		{"session company 5", func(t *testing.T) context.Context { return sessionContext(t, "7", "5") }, http.StatusInternalServerError, 5},
		{"no session", func(*testing.T) context.Context { return context.Background() }, http.StatusForbidden, 0},
		{"session without company", func(t *testing.T) context.Context { return sessionContext(t, "7", "") }, http.StatusForbidden, 0},
		{"company 0", func(t *testing.T) context.Context { return sessionContext(t, "7", "0") }, http.StatusForbidden, 0},
		{"negative company", func(t *testing.T) context.Context { return sessionContext(t, "7", "-3") }, http.StatusForbidden, 0},
	}
	for _, hc := range sevenReportHandlers() {
		for _, sc := range sessions {
			t.Run(hc.name+"/"+sc.name, func(t *testing.T) {
				repo := &scopeRepo{fail: true}
				h := scopeTestHandler(t, repo, nil)
				// A company_id in the query and in a form body must never be used.
				req := httptest.NewRequest(http.MethodGet, hc.path+"?company_id=99", strings.NewReader("company_id=99"))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req = req.WithContext(sc.ctx(t))
				rec := httptest.NewRecorder()
				hc.handler(h)(rec, req)
				if rec.Code != sc.wantStatus {
					t.Fatalf("status = %d, want %d (body %q)", rec.Code, sc.wantStatus, rec.Body.String())
				}
				if sc.wantCo == 0 {
					if repo.calls != 0 {
						t.Fatalf("repository called %d times without a session company", repo.calls)
					}
					return
				}
				if repo.calls != 1 || repo.scopes[0].CompanyID != sc.wantCo {
					t.Fatalf("scopes = %#v, want one call with CompanyID %d", repo.scopes, sc.wantCo)
				}
			})
		}
	}
}

func TestWriteScopeErrorMapsCompanyRequiredTo403(t *testing.T) {
	rec := httptest.NewRecorder()
	if !writeScopeError(rec, accounts.ErrCompanyRequired) || rec.Code != http.StatusForbidden {
		t.Fatalf("ErrCompanyRequired: handled=false or status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	if writeScopeError(rec, errScopeRepoStop) || writeScopeError(rec, nil) {
		t.Fatal("other errors must be left to the caller")
	}
}

// TestReportAsOfParameter: Trial Balance, Balance Sheet and Cash Flow read an
// optional as_of date; absent or empty means today, invalid means 400.
func TestReportAsOfParameter(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	asOfHandlers := sevenReportHandlers()
	asOfHandlers = []reportHandlerCase{asOfHandlers[0], asOfHandlers[1], asOfHandlers[3]}
	cases := []struct {
		name       string
		query      string
		wantStatus int
		wantAsOf   time.Time
	}{
		{"absent", "", http.StatusOK, time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC)},
		{"empty", "?as_of=", http.StatusOK, time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC)},
		{"valid", "?as_of=2026-06-15", http.StatusOK, time.Date(2026, time.June, 15, 0, 0, 0, 0, time.UTC)},
		{"invalid month", "?as_of=2026-13-01", http.StatusBadRequest, time.Time{}},
		{"wrong layout", "?as_of=15/06/2026", http.StatusBadRequest, time.Time{}},
		{"with time", "?as_of=2026-06-15T10:00:00Z", http.StatusBadRequest, time.Time{}},
		{"year 1 would mean no bound", "?as_of=0001-01-01", http.StatusBadRequest, time.Time{}},
		{"before 1900", "?as_of=1899-12-31", http.StatusBadRequest, time.Time{}},
		{"1900 accepted", "?as_of=1900-01-01", http.StatusOK, time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, hc := range asOfHandlers {
		for _, tc := range cases {
			t.Run(hc.name+"/"+tc.name, func(t *testing.T) {
				repo := &scopeRepo{}
				h := scopeTestHandler(t, repo, engine)
				req := httptest.NewRequest(http.MethodGet, hc.path+tc.query, nil).WithContext(sessionContext(t, "7", "5"))
				rec := httptest.NewRecorder()
				hc.handler(h)(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if tc.wantStatus != http.StatusOK {
					if repo.calls != 0 {
						t.Fatalf("repository called %d times for an invalid as_of", repo.calls)
					}
					return
				}
				if repo.calls != 1 || repo.scopes[0].CompanyID != 5 || !repo.scopes[0].AsOf.Equal(tc.wantAsOf) {
					t.Fatalf("scopes = %#v, want CompanyID 5 and AsOf %v", repo.scopes, tc.wantAsOf)
				}
				if hc.name == "balance sheet" {
					body := rec.Body.String()
					if !strings.Contains(body, "as of</span> "+tc.wantAsOf.Format("02 Jan 2006")+".") || strings.Contains(body, "00:00") {
						t.Fatalf("balance sheet as_of label wrong: %s", body)
					}
				}
			})
		}
	}
}

// TestReportsStartWithTheFiscalYear: what was posted before it is the opening balance. A
// from parameter starts later in the same year, and nothing else.
func TestReportsStartWithTheFiscalYear(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	for _, tc := range []struct {
		name, query   string
		month, status int
		year, from    string
	}{
		{"January", "", 1, 200, "2026-01-01", "2026-01-01"},
		{"July, before it", "", 7, 200, "2025-07-01", "2025-07-01"},
		{"June, in it", "", 6, 200, "2026-06-01", "2026-06-01"},
		{"as of", "?as_of=2026-07-01", 7, 200, "2026-07-01", "2026-07-01"},
		{"from", "?from=2026-04-01", 1, 200, "2026-01-01", "2026-04-01"},
		{"the first day", "?from=2025-07-01", 7, 200, "2025-07-01", "2025-07-01"},
		{"another year", "?from=2025-12-31", 1, 400, "", ""},
		{"after the end", "?from=2026-03-02&as_of=2026-03-01", 1, 400, "", ""},
		{"not a date", "?from=x", 1, 400, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &scopeRepo{}
			h := scopeTestHandler(t, repo, engine)
			h.books = func(context.Context, int64) (Books, error) {
				return Books{Currency: "USD", FiscalYearStart: tc.month}, nil
			}
			rec := httptest.NewRecorder()
			h.handleTrialBalance(rec, httptest.NewRequest(http.MethodGet, "/accounting/trial-balance"+tc.query, nil).WithContext(sessionContext(t, "7", "5")))
			if rec.Code != tc.status {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if tc.status != 200 {
				if repo.calls != 0 {
					t.Fatal("the ledger was read")
				}
				return
			}
			if got := repo.scopes[0].YearStart.Format(time.DateOnly) + " " + repo.scopes[0].From.Format(time.DateOnly); got != tc.year+" "+tc.from {
				t.Fatalf("year and from = %s", got)
			}
		})
	}
}

// TestPeriodReportsIgnoreAsOf: P&L, budget and the Excel exports do not read
// as_of, so even an invalid value is ignored and no date bound is sent.
func TestPeriodReportsIgnoreAsOf(t *testing.T) {
	all := sevenReportHandlers()
	for _, hc := range []reportHandlerCase{all[2], all[4], all[5], all[6]} {
		t.Run(hc.name, func(t *testing.T) {
			repo := &scopeRepo{fail: true}
			h := scopeTestHandler(t, repo, nil)
			req := httptest.NewRequest(http.MethodGet, hc.path+"?as_of=not-a-date", nil).WithContext(sessionContext(t, "7", "5"))
			rec := httptest.NewRecorder()
			hc.handler(h)(rec, req)
			if rec.Code == http.StatusBadRequest {
				t.Fatalf("%s read as_of (status 400)", hc.name)
			}
			if repo.calls != 1 || !repo.scopes[0].AsOf.IsZero() {
				t.Fatalf("scopes = %#v, want one call with zero AsOf", repo.scopes)
			}
		})
	}
}
