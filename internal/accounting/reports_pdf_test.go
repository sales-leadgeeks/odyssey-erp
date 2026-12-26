package accounting

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// capturePDFClient records the HTML it is asked to convert.
type capturePDFClient struct {
	calls int
	html  string
	pdf   []byte
	err   error
}

func (c *capturePDFClient) RenderHTML(_ context.Context, html string) ([]byte, error) {
	c.calls++
	c.html = html
	return c.pdf, c.err
}

// pdfRepo is scopeRepo plus the period and dimension filter of the P&L query,
// returning the golden balances for every query.
type pdfRepo struct {
	scopeRepo
	year   int
	month  time.Month
	filter reports.DimensionFilter
}

func (r *pdfRepo) ListBalancesForPeriodAndDimensions(_ context.Context, scope reports.BalanceScope, year int, month time.Month, filter reports.DimensionFilter) ([]reports.AccountBalance, error) {
	r.year, r.month, r.filter = year, month, filter
	return r.record(scope)
}

func goldenBalances(t *testing.T) []reports.AccountBalance {
	t.Helper()
	balances, err := goldenRepo{}.ListBalances(context.Background(), reports.BalanceScope{})
	if err != nil {
		t.Fatal(err)
	}
	return balances
}

func pdfTestHandler(t *testing.T, repo *pdfRepo, client PDFClient) *Handler {
	t.Helper()
	h := scopeTestHandler(t, &repo.scopeRepo, nil)
	h.accountService = accounts.NewService(repo)
	h.companyName = func(_ context.Context, id int64) (string, error) {
		return fmt.Sprintf("PT Contoh %d", id), nil
	}
	if client != nil {
		h.SetPDFClient(client)
	}
	return h
}

type pdfRouteCase struct {
	name     string
	path     string
	filename string
	handler  func(*Handler) http.HandlerFunc
}

func pdfRoutes() []pdfRouteCase {
	return []pdfRouteCase{
		{"trial balance", "/accounting/finance/reports/trial-balance/pdf", "trial-balance.pdf", func(h *Handler) http.HandlerFunc { return h.handleTrialBalancePDF }},
		{"profit and loss", "/accounting/finance/reports/pl/pdf", "profit-loss.pdf", func(h *Handler) http.HandlerFunc { return h.handleProfitLossPDF }},
		{"balance sheet", "/accounting/finance/reports/bs/pdf", "balance-sheet.pdf", func(h *Handler) http.HandlerFunc { return h.handleBalanceSheetPDF }},
		{"cash flow", "/accounting/finance/reports/cash-flow/pdf", "cash-flow.pdf", func(h *Handler) http.HandlerFunc { return h.handleCashFlowPDF }},
	}
}

func f2(v float64) string { return fmt.Sprintf("%.2f", v) }

// TestReportPDFRendersStatements: each PDF route renders its print template
// from the scoped balances, sends it to the client and returns the PDF as an
// attachment.
func TestReportPDFRendersStatements(t *testing.T) {
	balances := goldenBalances(t)
	tb := reports.BuildTrialBalance(balances)
	bs := reports.BuildBalanceSheet(balances)
	pl := reports.BuildProfitAndLoss(balances)
	cf := reports.BuildCashFlow(balances)
	want := map[string][]string{
		"trial balance": {"Trial Balance · Period as of 30 Jun 2026 · Branch All", "1100 – Kas", "2100 – Utang Usaha",
			f2(tb.TotalOpening), f2(tb.TotalDebit), f2(tb.TotalCredit), f2(tb.TotalClosing)},
		"profit and loss": {"Profit &amp; Loss · Period 2026-04 · Branch All", "4100 – Pendapatan", "5100 – Beban Operasional",
			f2(pl.Revenue.Total), f2(pl.Expense.Total), f2(pl.NetIncome)},
		"balance sheet": {"Balance Sheet · Period as of 30 Jun 2026 · Branch All", "1100 – Kas", "3100 – Modal",
			f2(bs.Assets.Total), f2(bs.Liabilities.Total), f2(bs.Equity.Total), f2(bs.TotalLiabilitiesAndEquity)},
		"cash flow": {"Cash Flow · Period as of 30 Jun 2026 · Branch All · Movements from 01 Jan 2026", cf.Operating.Label, cf.Financing.Label,
			f2(cf.Operating.Total), f2(cf.OpeningCash), f2(cf.NetChange), f2(cf.ClosingCash)},
	}
	for _, rc := range pdfRoutes() {
		t.Run(rc.name, func(t *testing.T) {
			repo := &pdfRepo{}
			client := &capturePDFClient{pdf: []byte("%PDF-1.7 test")}
			h := pdfTestHandler(t, repo, client)
			req := httptest.NewRequest(http.MethodGet, rc.path+"?period=2026-04", nil).WithContext(sessionContext(t, "7", "5"))
			rec := httptest.NewRecorder()
			rc.handler(h)(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
				t.Fatalf("Content-Type = %q", got)
			}
			if got, wantCD := rec.Header().Get("Content-Disposition"), `attachment; filename="`+rc.filename+`"`; got != wantCD {
				t.Fatalf("Content-Disposition = %q, want %q", got, wantCD)
			}
			if !bytes.Equal(rec.Body.Bytes(), client.pdf) {
				t.Fatalf("body = %q, want the client's PDF", rec.Body.Bytes())
			}
			if client.calls != 1 {
				t.Fatalf("client called %d times", client.calls)
			}
			if repo.calls != 1 || repo.scopes[0].CompanyID != 5 {
				t.Fatalf("scopes = %#v, want one call for company 5", repo.scopes)
			}
			for _, s := range append([]string{"PT Contoh 5"}, want[rc.name]...) {
				if !strings.Contains(client.html, s) {
					t.Errorf("HTML sent to the client lacks %q", s)
				}
			}
		})
	}
}

// TestReportPDFFailures covers the error statuses: 503 without a client and
// 403 without a session company (both before any query), 502 when the
// client fails, 400 for a bad as_of or period (before any query).
func TestReportPDFFailures(t *testing.T) {
	gotenbergDown := errors.New("gotenberg: connection refused")
	cases := []struct {
		name       string
		routes     []string // route names; nil means all three
		client     *capturePDFClient
		company    string
		query      string
		wantStatus int
		wantQuery  bool
		wantClient bool
	}{
		{"no client", nil, nil, "5", "", http.StatusServiceUnavailable, false, false},
		{"client error", nil, &capturePDFClient{err: gotenbergDown}, "5", "", http.StatusBadGateway, true, true},
		{"no session company", nil, &capturePDFClient{}, "", "", http.StatusForbidden, false, false},
		{"company 0", nil, &capturePDFClient{}, "0", "", http.StatusForbidden, false, false},
		{"invalid as_of", []string{"trial balance", "balance sheet"}, &capturePDFClient{}, "5", "?as_of=31-03-2026", http.StatusBadRequest, false, false},
		{"as_of year 1", []string{"trial balance", "balance sheet"}, &capturePDFClient{}, "5", "?as_of=0001-01-01", http.StatusBadRequest, false, false},
		{"invalid period", []string{"profit and loss"}, &capturePDFClient{}, "5", "?period=2026-13", http.StatusBadRequest, false, false},
	}
	for _, tc := range cases {
		for _, rc := range pdfRoutes() {
			if tc.routes != nil && !contains(tc.routes, rc.name) {
				continue
			}
			t.Run(tc.name+"/"+rc.name, func(t *testing.T) {
				repo := &pdfRepo{}
				var client PDFClient
				var fake *capturePDFClient
				if tc.client != nil {
					fresh := *tc.client
					fake = &fresh
					client = fake
				}
				h := pdfTestHandler(t, repo, client)
				req := httptest.NewRequest(http.MethodGet, rc.path+tc.query, nil).WithContext(sessionContext(t, "7", tc.company))
				rec := httptest.NewRecorder()
				rc.handler(h)(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if got := rec.Header().Get("Content-Type"); got == "application/pdf" {
					t.Fatal("error response sent as application/pdf")
				}
				if (repo.calls > 0) != tc.wantQuery {
					t.Fatalf("repository calls = %d, want query %v", repo.calls, tc.wantQuery)
				}
				if fake != nil && (fake.calls > 0) != tc.wantClient {
					t.Fatalf("client calls = %d, want client %v", fake.calls, tc.wantClient)
				}
			})
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestReportPDFAsOf: Trial Balance and Balance Sheet forward as_of to the
// balance query and print it date-only; without it they print today.
func TestReportPDFAsOf(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantAsOf  time.Time
		wantLabel string
	}{
		{"absent", "", time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC), "Period as of 30 Jun 2026 ·"},
		{"empty", "?as_of=", time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC), "Period as of 30 Jun 2026 ·"},
		{"given", "?as_of=2026-03-31", time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC), "Period as of 31 Mar 2026 ·"},
	}
	for _, rc := range pdfRoutes() {
		if rc.name == "profit and loss" {
			continue
		}
		for _, tc := range cases {
			t.Run(rc.name+"/"+tc.name, func(t *testing.T) {
				repo := &pdfRepo{}
				client := &capturePDFClient{pdf: []byte("%PDF")}
				h := pdfTestHandler(t, repo, client)
				req := httptest.NewRequest(http.MethodGet, rc.path+tc.query, nil).WithContext(sessionContext(t, "7", "5"))
				rec := httptest.NewRecorder()
				rc.handler(h)(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
				}
				if repo.calls != 1 || repo.scopes[0].CompanyID != 5 || !repo.scopes[0].AsOf.Equal(tc.wantAsOf) {
					t.Fatalf("scopes = %#v, want CompanyID 5 and AsOf %v", repo.scopes, tc.wantAsOf)
				}
				if !strings.Contains(client.html, tc.wantLabel) || strings.Contains(client.html, "00:00") {
					t.Fatalf("HTML lacks %q or prints a time of day", tc.wantLabel)
				}
			})
		}
	}
}

// TestProfitLossPDFPeriodAndDimensions: the P&L PDF uses the period and the
// dimension filter exactly as the P&L page does, and ignores as_of.
func TestProfitLossPDFPeriodAndDimensions(t *testing.T) {
	repo := &pdfRepo{}
	client := &capturePDFClient{pdf: []byte("%PDF")}
	h := pdfTestHandler(t, repo, client)
	req := httptest.NewRequest(http.MethodGet, "/accounting/finance/reports/pl/pdf?period=2026-04&department_id=3&cost_center_id=9&as_of=bad", nil).
		WithContext(sessionContext(t, "7", "5"))
	rec := httptest.NewRecorder()
	h.handleProfitLossPDF(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	if repo.year != 2026 || repo.month != time.April || repo.filter != (reports.DimensionFilter{DepartmentID: 3, CostCenterID: 9}) {
		t.Fatalf("query = %d-%d %#v, want 2026-04 with department 3, cost center 9", repo.year, repo.month, repo.filter)
	}
	if repo.calls != 1 || repo.scopes[0].CompanyID != 5 || !repo.scopes[0].AsOf.IsZero() {
		t.Fatalf("scopes = %#v, want company 5 and no as_of", repo.scopes)
	}
	if !strings.Contains(client.html, "Period 2026-04 ·") {
		t.Fatal("HTML lacks the period label")
	}
	if !strings.Contains(client.html, "Department: #3 · Cost centre: #9") {
		t.Fatalf("ids without names: HTML lacks the '#<id>' label")
	}

	lister := func(_ *http.Request, table string) []reportDimension {
		if table == "departments" {
			return []reportDimension{{ID: 3, Name: "Ops <&> Team"}}
		}
		return []reportDimension{{ID: 9, Name: "CC Jakarta"}}
	}
	for _, tc := range []struct {
		name, query, lister, want string
	}{
		{"names", "department_id=3&cost_center_id=9", "yes", "Department: Ops &lt;&amp;&gt; Team · Cost centre: CC Jakarta"},
		{"one id unknown", "department_id=3&cost_center_id=77", "yes", "Department: Ops &lt;&amp;&gt; Team · Cost centre: #77"},
		{"no filter", "", "yes", "Department: All · Cost centre: All"},
		{"no filter without lists", "", "", "Department: All · Cost centre: All"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &capturePDFClient{pdf: []byte("%PDF")}
			h := pdfTestHandler(t, &pdfRepo{}, client)
			if tc.lister != "" {
				h.dimensionLister = lister
			}
			req := httptest.NewRequest(http.MethodGet, "/accounting/finance/reports/pl/pdf?period=2026-04&"+tc.query, nil).
				WithContext(sessionContext(t, "7", "5"))
			rec := httptest.NewRecorder()
			h.handleProfitLossPDF(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(client.html, tc.want) {
				t.Fatalf("status = %d; HTML lacks %q", rec.Code, tc.want)
			}
		})
	}
}

// TestReportPDFCompanyNameFallback: an unreadable company row does not fail
// the PDF; the header falls back to "Company <id>".
func TestReportPDFCompanyNameFallback(t *testing.T) {
	repo := &pdfRepo{}
	client := &capturePDFClient{pdf: []byte("%PDF")}
	h := pdfTestHandler(t, repo, client)
	h.companyName = func(context.Context, int64) (string, error) { return "", errors.New("no rows") }
	req := httptest.NewRequest(http.MethodGet, "/accounting/finance/reports/trial-balance/pdf", nil).WithContext(sessionContext(t, "7", "5"))
	rec := httptest.NewRecorder()
	h.handleTrialBalancePDF(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(client.html, ">Company 5</h1>") {
		t.Fatalf("status = %d, want 200 with fallback company name in HTML", rec.Code)
	}
}

// TestReportPagesLinkToPDF: the Download PDF links carry as_of (Trial Balance,
// Balance Sheet) and the period and dimension query (P&L).
func TestReportPagesLinkToPDF(t *testing.T) {
	engine, err := view.NewEngine()
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	for _, tc := range []struct {
		name    string
		path    string
		handler func(*Handler) http.HandlerFunc
		want    string
	}{
		{"trial balance", "/accounting/trial-balance?as_of=2026-03-31", func(h *Handler) http.HandlerFunc { return h.handleTrialBalance }, `href="/accounting/finance/reports/trial-balance/pdf?from=2026-01-01&amp;as_of=2026-03-31"`},
		{"balance sheet", "/accounting/balance-sheet?as_of=2026-03-31", func(h *Handler) http.HandlerFunc { return h.handleBalanceSheet }, `href="/accounting/finance/reports/bs/pdf?as_of=2026-03-31"`},
		{"cash flow", "/accounting/cash-flow?as_of=2026-03-31", func(h *Handler) http.HandlerFunc { return h.handleCashFlow }, `href="/accounting/finance/reports/cash-flow/pdf?from=2026-01-01&amp;as_of=2026-03-31"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scopeTestHandler(t, &scopeRepo{}, engine)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil).WithContext(sessionContext(t, "7", "5"))
			rec := httptest.NewRecorder()
			tc.handler(h)(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("status = %d; body lacks %s", rec.Code, tc.want)
			}
		})
	}

	t.Run("profit and loss", func(t *testing.T) {
		// The P&L handler lists dimensions from the database, so render the
		// page template directly with the data renderProfitLoss builds.
		rec := httptest.NewRecorder()
		data := map[string]any{"Report": reports.BuildProfitAndLoss(goldenBalances(t)), "Currency": "IDR", "Period": "April 2026", "PeriodValue": "2026-04",
			"Filter": reports.DimensionFilter{DepartmentID: 3, CostCenterID: 9}, "Departments": []reportDimension{}, "CostCenters": []reportDimension{}}
		if err := engine.Render(rec, "pages/finance/pnl.html", view.TemplateData{Title: "Profit and Loss", Data: data}); err != nil {
			t.Fatal(err)
		}
		want := `href="/accounting/finance/reports/pl/pdf?period=2026-04&department_id=3&cost_center_id=9"`
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("P&L page lacks %s", want)
		}
	})
}
