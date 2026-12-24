package accounting

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// updateGolden regenerates the files under testdata/ instead of comparing
// against them: go test ./internal/accounting/ -run TestReportPagesGolden -update
var updateGolden = flag.Bool("update", false, "rewrite golden files in testdata/")

// goldenRepo returns a fixed balances result for every balance query,
// whatever the scope (the handlers' scoping is covered by report_scope_test.go).
type goldenRepo struct{}

func (goldenRepo) List(context.Context, int64) ([]accounts.Account, error) { return nil, nil }

func (goldenRepo) ListBalances(context.Context, reports.BalanceScope) ([]reports.AccountBalance, error) {
	return []reports.AccountBalance{
		{ID: 1, Code: "1100", Name: "Kas", Type: "ASSET", Opening: 1000, Debit: 5000, Credit: 1500},
		{ID: 2, Code: "1200", Name: "Piutang Usaha", Type: "ASSET", Debit: 2500, Credit: 500},
		{ID: 3, Code: "2100", Name: "Utang Usaha", Type: "LIABILITY", Opening: -500, Debit: 300, Credit: 1800},
		{ID: 4, Code: "3100", Name: "Modal", Type: "EQUITY", Opening: -500, Credit: 2000},
		{ID: 5, Code: "4100", Name: "Pendapatan", Type: "REVENUE", Credit: 3000},
		{ID: 6, Code: "5100", Name: "Beban Operasional", Type: "EXPENSE", Debit: 1000},
	}, nil
}

func (goldenRepo) ListBalancesForPeriod(context.Context, reports.BalanceScope, int, time.Month) ([]reports.AccountBalance, error) {
	return nil, nil
}

func (goldenRepo) ListBalancesForPeriodAndDimensions(context.Context, reports.BalanceScope, int, time.Month, reports.DimensionFilter) ([]reports.AccountBalance, error) {
	return nil, nil
}

// TestReportPagesGolden renders Trial Balance, Balance Sheet and Cash Flow
// through the real template engine with fixed data, session and clock, and
// compares the bodies with testdata/*.golden.html. The CSRF manager is nil so
// the token is empty; the clock is injected so the Balance Sheet date is fixed.
// The session company is 1. Each page is rendered with no as_of and with an
// empty as_of= (both mean no date bound) and both must equal the same golden.
// Regenerate only for an intended template or output change, never to silence
// a diff. Step 7.1 regenerated trial_balance and balance_sheet for its
// intended "Download PDF" links (one added line each; cash flow unchanged).
func TestReportPagesGolden(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, engine, nil, nil, nil)
	h.accountService = accounts.NewService(goldenRepo{})
	h.now = func() time.Time { return time.Date(2026, time.June, 30, 12, 0, 0, 0, time.UTC) }

	cases := []struct {
		name    string
		path    string
		handler http.HandlerFunc
		golden  string
	}{
		{"trial balance", "/accounting/trial-balance", h.handleTrialBalance, "trial_balance.golden.html"},
		{"balance sheet", "/accounting/balance-sheet", h.handleBalanceSheet, "balance_sheet.golden.html"},
		{"cash flow", "/accounting/cash-flow", h.handleCashFlow, "cashflow.golden.html"},
	}
	queries := []struct {
		name  string
		query string
	}{
		{"no as_of", ""},
		{"empty as_of", "?as_of="},
	}
	for _, tc := range cases {
		for _, q := range queries {
			if *updateGolden && q.query != "" {
				continue
			}
			t.Run(tc.name+"/"+q.name, func(t *testing.T) {
				ctx := sessionContext(t, "7", "1")
				req := httptest.NewRequest(http.MethodGet, tc.path+q.query, nil).WithContext(ctx)
				rec := httptest.NewRecorder()
				tc.handler(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				got := rec.Body.Bytes()
				path := filepath.Join("testdata", tc.golden)
				if *updateGolden {
					if err := os.MkdirAll("testdata", 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, got, 0o644); err != nil {
						t.Fatal(err)
					}
					return
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read golden (run with -update to create): %v", err)
				}
				if string(want) != string(got) {
					t.Errorf("%s differs from golden (run with -update only for an intended change)\n--- want (%d bytes)\n+++ got (%d bytes)", tc.golden, len(want), len(got))
				}
			})
		}
	}
}
