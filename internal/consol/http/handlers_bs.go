package http

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// BalanceSheetHandler serves the consolidated balance sheet.
type BalanceSheetHandler struct {
	groups      GroupLister
	logger      *slog.Logger
	service     *consol.BalanceSheetService
	templates   *view.Engine
	csrf        *shared.CSRFManager
	sessions    *shared.SessionManager
	rbac        rbac.Middleware
	rateLimit   func(http.Handler) http.Handler
	pdfExporter pdfExporter
}

// NewBalanceSheetHandler constructs the handler instance.
func NewBalanceSheetHandler(logger *slog.Logger, service *consol.BalanceSheetService, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, pdfClient PDFRenderClient) (*BalanceSheetHandler, error) {
	if templates == nil {
		return nil, fmt.Errorf("consol bs handler: template engine required")
	}
	exporter, err := newPDFExporter(logger, pdfClient)
	if err != nil {
		return nil, err
	}
	return &BalanceSheetHandler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, rateLimit: exportLimit(), pdfExporter: exporter}, nil
}

// MountRoutes registers the endpoints of the consolidated balance sheet.
func (h *BalanceSheetHandler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolView))
		r.Get("/finance/consol/bs", h.HandleGet)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolExport))
		r.Use(h.rateLimit)
		r.Get("/finance/consol/bs/export.csv", h.HandleExportCSV)
		r.Get("/finance/consol/bs/pdf", h.HandleExportPDF)
	})
}

// HandleGet renders the page.
func (h *BalanceSheetHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	filters, problems := parseFilters(r)
	vm := ConsolBSViewModel{Filters: ConsolBSFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities}}
	if len(problems) == 0 {
		report, warnings, err := h.service.Build(r.Context(), consol.BalanceSheetFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities})
		if err != nil {
			problems["general"] = message(err)
		} else {
			vm = NewConsolBSViewModel(report, warnings)
		}
	}
	vm.Errors = problems
	vm.Groups = groupsOf(r, h.groups)
	data := view.TemplateData{Title: "Consolidated Balance Sheet", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: vm}
	if err := h.templates.Render(w, "pages/finance/consol_bs.html", data); err != nil {
		h.logger.Error("render consol bs", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

// HandleExportCSV answers with the statement as CSV.
func (h *BalanceSheetHandler) HandleExportCSV(w http.ResponseWriter, r *http.Request) {
	report, warnings, ok := h.build(w, r)
	if !ok {
		return
	}
	if len(warnings) > 0 {
		w.Header().Set("X-Consol-Warning", strings.Join(warnings, "; "))
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=bs-%d-%s.csv", report.Filters.GroupID, report.Filters.Period))
	if err := writeBSCsv(w, report, warnings); err != nil {
		h.logger.Error("stream consol bs csv", slog.Any("error", err))
	}
}

// HandleExportPDF answers with the statement as PDF.
func (h *BalanceSheetHandler) HandleExportPDF(w http.ResponseWriter, r *http.Request) {
	if h.pdfExporter == nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	report, warnings, ok := h.build(w, r)
	if !ok {
		return
	}
	h.pdfExporter.Serve(w, r, "consol_bs_pdf.html", fmt.Sprintf("consol_bs-%d-%s.pdf", report.Filters.GroupID, report.Filters.Period), NewConsolBSViewModel(report, warnings))
}

// build makes the statement of an export, or answers why there is none.
func (h *BalanceSheetHandler) build(w http.ResponseWriter, r *http.Request) (report consol.BalanceSheetReport, warnings []string, ok bool) {
	filters, problems := parseFilters(r)
	var err error
	if len(problems) == 0 {
		report, warnings, err = h.service.Build(r.Context(), consol.BalanceSheetFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities})
	}
	return report, warnings, !refuse(w, h.logger, problems, err)
}
