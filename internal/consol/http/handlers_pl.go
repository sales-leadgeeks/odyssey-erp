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

// ProfitLossHandler serves the consolidated profit and loss.
type ProfitLossHandler struct {
	groups      GroupLister
	logger      *slog.Logger
	service     *consol.ProfitLossService
	templates   *view.Engine
	csrf        *shared.CSRFManager
	sessions    *shared.SessionManager
	rbac        rbac.Middleware
	rateLimit   func(http.Handler) http.Handler
	pdfExporter pdfExporter
}

// NewProfitLossHandler constructs the handler instance.
func NewProfitLossHandler(logger *slog.Logger, service *consol.ProfitLossService, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, pdfClient PDFRenderClient) (*ProfitLossHandler, error) {
	if templates == nil {
		return nil, fmt.Errorf("consol pl handler: template engine required")
	}
	exporter, err := newPDFExporter(logger, pdfClient)
	if err != nil {
		return nil, err
	}
	return &ProfitLossHandler{logger: logger, service: service, templates: templates, csrf: csrf, sessions: sessions, rbac: rbac, rateLimit: exportLimit(), pdfExporter: exporter}, nil
}

// MountRoutes registers the endpoints of the consolidated profit and loss.
func (h *ProfitLossHandler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolView))
		r.Get("/finance/consol/pl", h.HandleGet)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolExport))
		r.Use(h.rateLimit)
		r.Get("/finance/consol/pl/export.csv", h.HandleExportCSV)
		r.Get("/finance/consol/pl/pdf", h.HandleExportPDF)
	})
}

// HandleGet renders the page.
func (h *ProfitLossHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	filters, problems := parseFilters(r)
	vm := ConsolPLViewModel{Filters: ConsolPLFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities}}
	if len(problems) == 0 {
		report, warnings, err := h.service.Build(r.Context(), consol.ProfitLossFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities})
		if err != nil {
			problems["general"] = message(err)
		} else {
			vm = NewConsolPLViewModel(report, warnings)
		}
	}
	vm.Errors = problems
	vm.Groups = groupsOf(r, h.groups)
	data := view.TemplateData{Title: "Consolidated Profit & Loss", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: vm}
	if err := h.templates.Render(w, "pages/finance/consol_pl.html", data); err != nil {
		h.logger.Error("render consol pl", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

// HandleExportCSV answers with the statement as CSV.
func (h *ProfitLossHandler) HandleExportCSV(w http.ResponseWriter, r *http.Request) {
	report, warnings, ok := h.build(w, r)
	if !ok {
		return
	}
	if len(warnings) > 0 {
		w.Header().Set("X-Consol-Warning", strings.Join(warnings, "; "))
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=pl-%d-%s.csv", report.Filters.GroupID, report.Filters.Period))
	if err := writePLCSV(w, report, warnings); err != nil {
		h.logger.Error("stream consol pl csv", slog.Any("error", err))
	}
}

// HandleExportPDF answers with the statement as PDF.
func (h *ProfitLossHandler) HandleExportPDF(w http.ResponseWriter, r *http.Request) {
	if h.pdfExporter == nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	report, warnings, ok := h.build(w, r)
	if !ok {
		return
	}
	h.pdfExporter.Serve(w, r, "consol_pl_pdf.html", fmt.Sprintf("consol_pl-%d-%s.pdf", report.Filters.GroupID, report.Filters.Period), NewConsolPLViewModel(report, warnings))
}

// build makes the statement of an export, or answers why there is none.
func (h *ProfitLossHandler) build(w http.ResponseWriter, r *http.Request) (report consol.ProfitLossReport, warnings []string, ok bool) {
	filters, problems := parseFilters(r)
	var err error
	if len(problems) == 0 {
		report, warnings, err = h.service.Build(r.Context(), consol.ProfitLossFilters{GroupID: filters.GroupID, Period: filters.Period, Entities: filters.Entities})
	}
	return report, warnings, !refuse(w, h.logger, problems, err)
}
