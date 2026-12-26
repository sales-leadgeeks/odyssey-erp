package accounting

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/web"
)

// PDFClient converts rendered HTML to a PDF (Gotenberg in production).
type PDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

// CompanyNameFunc returns the display name of a company.
type CompanyNameFunc func(ctx context.Context, companyID int64) (string, error)

// loadReportPDFTemplates parses the print templates of the statements once.
var loadReportPDFTemplates = sync.OnceValues(func() (*template.Template, error) {
	return template.ParseFS(web.Templates,
		"templates/reports/tb_pdf.html",
		"templates/reports/pl_pdf.html",
		"templates/reports/bs_pdf.html",
		"templates/reports/cf_pdf.html",
	)
})

// SetPDFClient sets the client used to convert the statement PDFs. Without
// one the PDF routes answer 503.
func (h *Handler) SetPDFClient(client PDFClient) {
	h.pdf = client
}

// companyNameFromDB reads companies.name for the PDF header.
func companyNameFromDB(db *pgxpool.Pool) CompanyNameFunc {
	return func(ctx context.Context, companyID int64) (string, error) {
		if db == nil {
			return "", errors.New("no database")
		}
		var name string
		if err := db.QueryRow(ctx, `SELECT name FROM companies WHERE id = $1`, companyID).Scan(&name); err != nil {
			return "", fmt.Errorf("read company %d name: %w", companyID, err)
		}
		return name, nil
	}
}

// reportCompanyName returns the company's name for a PDF header, falling back
// to "Company <id>" (and logging) when it cannot be read.
func (h *Handler) reportCompanyName(ctx context.Context, companyID int64) string {
	if h.companyName != nil {
		name, err := h.companyName(ctx, companyID)
		if err == nil && strings.TrimSpace(name) != "" {
			return name
		}
		if err != nil {
			h.logger.Warn("report PDF: company name unavailable", slog.Int64("company_id", companyID), slog.Any("error", err))
		}
	}
	return fmt.Sprintf("Company %d", companyID)
}

// asOfPeriodLabel is the "as of" label of the cumulative statements: the
// as_of date when given, otherwise today. Date only.
func (h *Handler) asOfPeriodLabel(scope reports.BalanceScope) string {
	day := scope.AsOf
	if day.IsZero() {
		day = h.now()
	}
	return "as of " + day.Format("02 Jan 2006")
}

// requirePDFClient writes 503 and returns false when no PDF client is set.
func (h *Handler) requirePDFClient(w http.ResponseWriter) bool {
	if h.pdf == nil {
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, "Layanan PDF belum tersedia")
		return false
	}
	return true
}

func (h *Handler) handleTrialBalancePDF(w http.ResponseWriter, r *http.Request) {
	if !h.requirePDFClient(w) {
		return
	}
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	books, ok := h.reportYear(w, r, &scope)
	if !ok {
		return
	}
	balances, err := h.accountService.ListBalances(r.Context(), scope)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	vm := reports.TrialBalanceViewModel{
		CompanyName: h.reportCompanyName(r.Context(), scope.CompanyID),
		PeriodLabel: h.asOfPeriodLabel(scope),
		From:        scope.From.Format("02 Jan 2006"),
		Currency:    books.Currency,
		BranchName:  "All",
		Report:      reports.BuildTrialBalance(balances),
	}
	h.writeReportPDF(w, r, "reports/tb_pdf.html", "trial-balance.pdf", vm)
}

func (h *Handler) handleBalanceSheetPDF(w http.ResponseWriter, r *http.Request) {
	if !h.requirePDFClient(w) {
		return
	}
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	books, ok := h.reportYear(w, r, &scope)
	if !ok {
		return
	}
	balances, err := h.accountService.ListBalances(r.Context(), scope)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	vm := reports.BalanceSheetViewModel{
		CompanyName: h.reportCompanyName(r.Context(), scope.CompanyID),
		PeriodLabel: h.asOfPeriodLabel(scope),
		Currency:    books.Currency,
		BranchName:  "All",
		Report:      reports.BuildBalanceSheet(balances),
	}
	h.writeReportPDF(w, r, "reports/bs_pdf.html", "balance-sheet.pdf", vm)
}

func (h *Handler) handleCashFlowPDF(w http.ResponseWriter, r *http.Request) {
	if !h.requirePDFClient(w) {
		return
	}
	cf, scope, books, ok := h.cashFlow(w, r)
	if !ok {
		return
	}
	vm := reports.CashFlowViewModel{
		CompanyName: h.reportCompanyName(r.Context(), scope.CompanyID),
		PeriodLabel: h.asOfPeriodLabel(scope),
		From:        scope.From.Format("02 Jan 2006"),
		BranchName:  "All",
		Currency:    books.Currency,
		Report:      cf,
	}
	h.writeReportPDF(w, r, "reports/cf_pdf.html", "cash-flow.pdf", vm)
}

func (h *Handler) handleProfitLossPDF(w http.ResponseWriter, r *http.Request) {
	if !h.requirePDFClient(w) {
		return
	}
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	year, month, err := budgetPeriod(r, time.Now())
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Periode harus berformat YYYY-MM")
		return
	}
	filter := dimensionFilter(r)
	balances, err := h.accountService.ListBalancesForPeriodAndDimensions(r.Context(), scope, year, month, filter)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	period := fmt.Sprintf("%04d-%02d", year, month)
	vm := profitLossPDFViewModel{
		ProfitAndLossViewModel: reports.ProfitAndLossViewModel{
			CompanyName:  h.reportCompanyName(r.Context(), scope.CompanyID),
			PeriodLabel:  period,
			BranchName:   "All",
			FilterPeriod: period,
			Report:       reports.BuildProfitAndLoss(balances),
		},
		DepartmentName: dimensionName(filter.DepartmentID, h.listDimensions(r, "departments")),
		CostCenterName: dimensionName(filter.CostCenterID, h.listDimensions(r, "cost_centers")),
	}
	h.writeReportPDF(w, r, "reports/pl_pdf.html", "profit-loss.pdf", vm)
}

// profitLossPDFViewModel adds the dimension filter labels to the P&L view
// model for the print template.
type profitLossPDFViewModel struct {
	reports.ProfitAndLossViewModel
	DepartmentName string
	CostCenterName string
}

// dimensionName labels a selected dimension: "All" when none is selected, the
// name from the loaded list, or "#<id>" when the list has no such row.
func dimensionName(id int64, items []reportDimension) string {
	if id == 0 {
		return "All"
	}
	for _, item := range items {
		if item.ID == id {
			return item.Name
		}
	}
	return fmt.Sprintf("#%d", id)
}

// writeReportPDF renders the print template with the view model as .Data,
// converts it through the PDF client (502 on failure) and writes it as an
// attachment.
func (h *Handler) writeReportPDF(w http.ResponseWriter, r *http.Request, templateName, filename string, data any) {
	tpl, err := loadReportPDFTemplates()
	if err != nil {
		h.reportError(w, fmt.Errorf("parse report PDF templates: %w", err))
		return
	}
	var html bytes.Buffer
	if err := tpl.ExecuteTemplate(&html, templateName, struct{ Data any }{Data: data}); err != nil {
		h.reportError(w, fmt.Errorf("render %s: %w", templateName, err))
		return
	}
	pdf, err := h.pdf.RenderHTML(r.Context(), html.String())
	if err != nil {
		h.logger.Error("convert report PDF", slog.String("report", filename), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusBadGateway, "Gagal membuat PDF laporan")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	if _, err := w.Write(pdf); err != nil {
		h.logger.Error("write report PDF response", slog.String("report", filename), slog.Any("error", err))
	}
}
