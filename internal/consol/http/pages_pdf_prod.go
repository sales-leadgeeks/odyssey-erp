//go:build production || pdf

package http

import (
	"bytes"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"

	"github.com/odyssey-erp/odyssey-erp/web"
)

type pdfPages struct {
	logger    *slog.Logger
	client    PDFRenderClient
	templates *template.Template
}

func newPDFExporter(logger *slog.Logger, client PDFRenderClient) (pdfExporter, error) {
	if client == nil {
		return nil, nil
	}
	funcs := template.FuncMap{"formatDecimal": func(v float64) string { return fmt.Sprintf("%.2f", v) }}
	templates, err := template.New("").Funcs(funcs).ParseFS(web.Templates, "templates/reports/finance/consol_*_pdf.html")
	if err != nil {
		return nil, err
	}
	return &pdfPages{logger: logger, client: client, templates: templates}, nil
}

func (p *pdfPages) Serve(w http.ResponseWriter, r *http.Request, page, filename string, data any) {
	buf := &bytes.Buffer{}
	if err := p.templates.ExecuteTemplate(buf, "reports/finance/"+page, data); err != nil {
		p.logger.Error("render consolidation pdf", slog.String("page", page), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	pdf, err := p.client.RenderHTML(r.Context(), buf.String())
	if err != nil {
		p.logger.Error("generate consolidation pdf", slog.String("page", page), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)
	_, _ = w.Write(pdf)
}
