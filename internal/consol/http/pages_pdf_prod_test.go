//go:build production || pdf

package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// pdfOfHTML keeps the HTML that would become a PDF.
type pdfOfHTML struct{ html string }

func (p *pdfOfHTML) RenderHTML(_ context.Context, html string) ([]byte, error) {
	p.html = html
	return []byte("PDF"), nil
}

// trialRepo adds what the trial balance reads besides the balance sheet.
type trialRepo struct{ *stubBSRepo }

func (trialRepo) GetGroup(context.Context, int64) (string, string, error) { return "Suite", "USD", nil }
func (trialRepo) Members(context.Context, int64) ([]consol.MemberRow, error) {
	return []consol.MemberRow{{CompanyID: 1, Name: "Alpha", Enabled: true}}, nil
}
func (trialRepo) WithoutCompany(context.Context, string) (int64, error) { return 0, nil }

// TestEveryStatementIsAPDF: two of the three were empty pages, for their template has
// another name than its file.
func TestEveryStatementIsAPDF(t *testing.T) {
	printer, csrf, templates := &pdfOfHTML{}, shared.NewCSRFManager("secret"), newTestTemplates(t)
	bs, err := NewBalanceSheetHandler(newTestLogger(), consol.NewBalanceSheetService(balancedBooks(t)), templates, csrf, nil, rbac.Middleware{}, printer)
	if err != nil {
		t.Fatal(err)
	}
	result := &stubPLRepo{rows: []consol.ConsolBalanceByTypeQueryRow{{GroupAccountCode: "4000", GroupAccountName: "Sales", AccountType: "REVENUE", MembersJSON: makeMembersJSON(t, member{id: 1, name: "Alpha", amount: -500})}}, unmapped: []string{"Alpha: account 1999 is not mapped"}}
	pl, err := NewProfitLossHandler(newTestLogger(), consol.NewProfitLossService(result), templates, csrf, nil, rbac.Middleware{}, printer)
	if err != nil {
		t.Fatal(err)
	}
	books := balancedBooks(t)
	tb, err := NewHandler(newTestLogger(), consol.NewService(trialRepo{books}), bs, pl, templates, csrf, nil, rbac.Middleware{}, printer)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		serve http.HandlerFunc
		want  []string
	}{
		"bs": {bs.HandleExportPDF, []string{"Consolidated Balance Sheet", "Cash", "1007.00", "USD"}},
		"pl": {pl.HandleExportPDF, []string{"Consolidated Profit", "Sales", "500.00", "USD"}},
		"tb": {tb.handleExportPDF, []string{"Consolidated Trial Balance", "Payables", "-1007.00", "USD"}},
	} {
		printer.html = ""
		rr := httptest.NewRecorder()
		test.serve(rr, httptest.NewRequest(http.MethodGet, "/?group=1&period=2024-01", nil))
		if rr.Code != http.StatusOK || rr.Body.String() != "PDF" {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
		for _, want := range append(test.want, "Alpha: account 1999 is not mapped", "</html>") {
			if !strings.Contains(printer.html, want) {
				t.Errorf("%s lacks %q: %s", name, want, printer.html)
			}
		}
	}
	books.memberCurrencies = map[int64]string{1: "EUR"}
	rr := httptest.NewRecorder()
	tb.handleExportPDF(rr, httptest.NewRequest(http.MethodGet, "/?group=1&period=2024-01", nil))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "The rates EURUSD for 2024-01 are missing") {
		t.Errorf("without a rate: %d %s", rr.Code, rr.Body.String())
	}
}
