package audit

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"sync"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/web"
)

// ErrPDFUnavailable is returned when PDF export is not configured.
var ErrPDFUnavailable = errors.New("audit export: pdf unavailable")

// ErrPDFConversion wraps errors from the PDF client (Gotenberg). Handlers map
// only this error to 502; template and other render errors are internal.
var ErrPDFConversion = errors.New("audit export: pdf conversion failed")

// MaxPDFRows caps the rows printed in the audit timeline PDF. It is
// lower than that of the CSV, to stay printable. The cap is applied in SQL: the PDF handler fetches
// MaxPDFRows+1 rows, and when that extra row comes back the PDF prints the
// first MaxPDFRows and its footer says more rows exist and to use the CSV.
const MaxPDFRows = 2000

// MaxCSVRows is how many rows a CSV export holds at most. More are refused rather than
// cut off: the file would pass for the whole trail.
const MaxCSVRows = 100000

const auditTimelinePDFTemplate = "reports/audit_timeline_pdf.html"

// PDFClient converts rendered HTML to a PDF (Gotenberg in production).
type PDFClient interface {
	RenderHTML(ctx context.Context, html string) ([]byte, error)
}

// loadAuditPDFTemplate parses the audit timeline print template once.
var loadAuditPDFTemplate = sync.OnceValues(func() (*template.Template, error) {
	return template.ParseFS(web.Templates, "templates/"+auditTimelinePDFTemplate)
})

// Exporter mengelola ekspor CSV/PDF untuk timeline audit.
type Exporter struct {
	templates *view.Engine
	pdf       PDFClient
	now       func() time.Time
}

// NewExporter membangun exporter dengan template engine opsional.
func NewExporter(templates *view.Engine) *Exporter {
	return &Exporter{templates: templates, now: time.Now}
}

// SetPDFClient sets the client used to convert the timeline PDF. Without one
// RenderPDF returns ErrPDFUnavailable.
func (e *Exporter) SetPDFClient(client PDFClient) {
	e.pdf = client
}

// WriteCSV menuliskan data timeline ke CSV.
func (e *Exporter) WriteCSV(rows []TimelineRow) ([]byte, error) {
	buf := &bytes.Buffer{}
	writer := csv.NewWriter(buf)
	header := []string{"Timestamp", "Actor", "Action", "Entity", "Entity ID", "Period", "Journal No"}
	if err := writer.Write(header); err != nil {
		return nil, err
	}
	for _, row := range rows {
		record := []string{
			row.At.Format(time.RFC3339),
			row.Actor,
			row.Action,
			row.Entity,
			row.EntityID,
			row.Period,
			row.JournalNo,
		}
		if err := shared.WriteCSVRow(writer, record...); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// pdfViewModel is the data given to the audit timeline print template.
// When Truncated is set the total is unknown (only MaxPDFRows+1 rows were
// fetched), so the template prints "more than MaxRows" instead of a count.
type pdfViewModel struct {
	Filters     FiltersViewModel
	Rows        []TimelineRow
	Truncated   bool
	MaxRows     int
	GeneratedAt time.Time
}

// RenderPDF renders the timeline print template and converts it to a PDF.
// vm.Rows is expected to hold at most MaxPDFRows+1 rows (see MaxPDFRows); any
// row past MaxPDFRows only marks the PDF as truncated. It returns
// ErrPDFUnavailable only when no PDF client is set, and wraps PDF client
// errors in ErrPDFConversion.
func (e *Exporter) RenderPDF(ctx context.Context, vm ViewModel) ([]byte, error) {
	if e == nil || e.pdf == nil {
		return nil, ErrPDFUnavailable
	}
	tpl, err := loadAuditPDFTemplate()
	if err != nil {
		return nil, fmt.Errorf("parse audit timeline PDF template: %w", err)
	}
	rows := vm.Rows
	truncated := len(rows) > MaxPDFRows
	if truncated {
		rows = rows[:MaxPDFRows]
	}
	now := time.Now
	if e.now != nil {
		now = e.now
	}
	data := pdfViewModel{
		Filters:     vm.Filters,
		Rows:        rows,
		Truncated:   truncated,
		MaxRows:     MaxPDFRows,
		GeneratedAt: now(),
	}
	var html bytes.Buffer
	if err := tpl.ExecuteTemplate(&html, auditTimelinePDFTemplate, struct{ Data pdfViewModel }{Data: data}); err != nil {
		return nil, fmt.Errorf("render audit timeline PDF: %w", err)
	}
	pdf, err := e.pdf.RenderHTML(ctx, html.String())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPDFConversion, err)
	}
	return pdf, nil
}
