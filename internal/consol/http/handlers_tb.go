package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires consolidation TB endpoints.
type Handler struct {
	groups      GroupLister
	setup       *consol.Setup
	logger      *slog.Logger
	service     *consol.Service
	bs          *BalanceSheetHandler
	pl          *ProfitLossHandler
	templates   *view.Engine
	pdfExporter pdfExporter
	csrf        *shared.CSRFManager
	sessions    *shared.SessionManager
	rbac        rbac.Middleware
	rateLimit   func(http.Handler) http.Handler
}

// PDFRenderClient defines the minimal subset of the report client we use.
type PDFRenderClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

// NewHandler constructs the consolidation handler.
func NewHandler(logger *slog.Logger, service *consol.Service, bs *BalanceSheetHandler, pl *ProfitLossHandler, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, pdfClient PDFRenderClient) (*Handler, error) {
	if templates == nil {
		return nil, fmt.Errorf("consol handler: template engine required")
	}
	pdfExporter, err := newPDFExporter(logger, pdfClient)
	if err != nil {
		return nil, err
	}
	return &Handler{
		logger:      logger,
		service:     service,
		bs:          bs,
		pl:          pl,
		templates:   templates,
		pdfExporter: pdfExporter,
		csrf:        csrf,
		sessions:    sessions,
		rbac:        rbac,
		rateLimit:   exportLimit(),
	}, nil
}

// MountRoutes registers consolidation trial balance routes.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolView))
		r.Get("/finance/consol", h.handleDashboard)
		r.Get("/finance/consol/tb", h.handleGetTB)
	})
	if h.setup != nil {
		r.Group(h.mountSetup)
	}
	r.Get("/consol", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/finance/consol", http.StatusSeeOther)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermFinanceConsolExport))
		r.Use(h.rateLimit)
		r.Get("/finance/consol/tb/export.csv", h.handleExportCSV)
		r.Get("/finance/consol/tb/pdf", h.handleExportPDF)
	})

	if h.bs != nil {
		h.bs.MountRoutes(r)
	}
	if h.pl != nil {
		h.pl.MountRoutes(r)
	}
}

func (h *Handler) handleGetTB(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	filter, problems := parseFilters(r)
	vm := FromDomain(consol.TrialBalance{Filters: filter})
	if len(problems) == 0 {
		tb, err := h.service.GetConsolidatedTB(r.Context(), filter)
		if err != nil {
			problems["general"] = message(err)
		} else {
			vm = FromDomain(tb)
		}
	}
	vm.Errors = problems
	vm.Groups = groupsOf(r, h.groups)
	data := view.TemplateData{
		Title:       "Consolidated Trial Balance",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        vm,
	}
	if err := h.templates.Render(w, "pages/finance/consol_tb.html", data); err != nil {
		h.logger.Error("render consol tb", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *Handler) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	tb, ok := h.build(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=consolidated_tb.csv")
	if err := writeTBCsv(w, tb, tb.Warnings); err != nil {
		h.logger.Error("stream consol tb csv", slog.Any("error", err))
	}
}

func (h *Handler) handleExportPDF(w http.ResponseWriter, r *http.Request) {
	if h.pdfExporter == nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if tb, ok := h.build(w, r); ok {
		h.pdfExporter.Serve(w, r, "consol_tb_pdf.html", "consolidated_tb.pdf", FromDomain(tb))
	}
}

// build makes the trial balance of an export, or answers why there is none.
func (h *Handler) build(w http.ResponseWriter, r *http.Request) (tb consol.TrialBalance, ok bool) {
	filter, problems := parseFilters(r)
	var err error
	if len(problems) == 0 {
		tb, err = h.service.GetConsolidatedTB(r.Context(), filter)
	}
	return tb, !refuse(w, h.logger, problems, err)
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}

	data := view.TemplateData{
		Title:       "Consolidation Dashboard",
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        map[string]any{"Groups": groupsOf(r, h.groups)},
	}
	if err := h.templates.Render(w, "pages/finance/consol_dashboard.html", data); err != nil {
		h.logger.Error("render consol dashboard", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}
