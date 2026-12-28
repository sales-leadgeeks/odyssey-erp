package report

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/web"
)

// Handler manages report endpoints.
type Handler struct {
	client    *Client
	logger    *slog.Logger
	templates *template.Template
	documents Documents
}

// NewHandler creates a report handler.
func NewHandler(client *Client, logger *slog.Logger) *Handler {
	funcMap := template.FuncMap{
		"formatDate": func(v any) string {
			var t time.Time
			switch tv := v.(type) {
			case time.Time:
				t = tv
			case pgtype.Date:
				if tv.Valid {
					t = tv.Time
				}
			case pgtype.Timestamptz:
				if tv.Valid {
					t = tv.Time
				}
			}
			if t.IsZero() {
				return ""
			}
			return t.Format("02 Jan 2006")
		},
		"formatDecimal": func(v float64) string {
			return strconv.FormatFloat(v, 'f', 2, 64)
		},
		"formatPercent": func(v float64) string {
			return strconv.FormatFloat(v, 'f', 2, 64) + "%"
		},
		"abs": func(v float64) float64 {
			if v < 0 {
				return -v
			}
			return v
		},
		"formatDatePtr": func(t *time.Time) string {
			if t == nil || t.IsZero() {
				return ""
			}
			return t.Format("02 Jan 2006")
		},
		"deref": func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		},
		"formatQty": func(v float64) string {
			return strconv.FormatFloat(v, 'f', -1, 64)
		},
		"formatDateTime": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Format("02 Jan 2006 15:04")
		},
		"now": func() time.Time {
			return time.Now()
		},
		"replace": func(s, old, new string) string {
			return strings.ReplaceAll(s, old, new)
		},
		"lower": func(s string) string {
			return strings.ToLower(s)
		},
	}
	tpl, err := template.New("reports").Funcs(funcMap).ParseFS(web.Templates, "templates/reports/*.html")
	if err != nil {
		logger.Error("parse report templates", slog.Any("error", err))
	}
	return &Handler{client: client, logger: logger, templates: tpl}
}

// SetDocuments connects the printed documents to their modules.
func (h *Handler) SetDocuments(documents Documents) { h.documents = documents }

// MountRoutes registers report routes. A printed document needs the permission to see it, which
// allow checks.
func (h *Handler) MountRoutes(r chi.Router, allow func(permissions ...string) func(http.Handler) http.Handler) {
	r.Get("/ping", h.ping)
	r.Post("/sample", h.sample)
	r.With(allow("inventory.view")).Get("/stock-card/pdf", h.stockCardPDF)
	r.With(allow("procurement.view")).Get("/grn/pdf", h.grnPDF)
}

func (h *Handler) ping(w http.ResponseWriter, r *http.Request) {
	// Check Gotenberg service
	status := "ok"
	statusErr := "-"
	latency := "-"
	statusClass := "ping-status--ok"

	if h.client != nil {
		start := time.Now()
		if err := h.client.Ping(r.Context()); err != nil {
			status = "error"
			statusErr = err.Error()
			statusClass = "ping-status--error"
			h.logger.Warn("gotenberg ping failed", slog.Any("error", err))
		}
		latency = time.Since(start).Round(time.Millisecond).String()
	} else {
		status = "error"
		statusErr = "Not configured"
		statusClass = "ping-status--error"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	html := `<!DOCTYPE html>
<html lang="id" data-theme="dark">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Report Ping - Odyssey ERP</title>
    <link rel="stylesheet" href="/static/css/main.css">
</head>
<body style="background: var(--bg-app); min-height: 100vh;">
    <main class="ping-page">
        <a href="/" class="ping-back">← Back to Dashboard</a>
        
        <header class="ping-header">
            <h1 class="ping-header__title">Service Status</h1>
            <p class="ping-header__subtitle">Connection health check for report services</p>
        </header>

        <section class="ping-section">
            <header class="ping-section__header">
                <h2 class="ping-section__title">Services</h2>
            </header>
            <div class="ping-section__body">
                <table class="ping-table">
                    <thead>
                        <tr>
                            <th scope="col">Service</th>
                            <th scope="col">Status</th>
                            <th scope="col">Latency</th>
                            <th scope="col">Details</th>
                        </tr>
                    </thead>
                    <tbody>
                        <tr>
                            <td class="ping-table__name">Gotenberg (PDF)</td>
                            <td><span class="ping-status ` + statusClass + `">` + status + `</span></td>
                            <td class="ping-table__latency">` + latency + `</td>
                            <td class="ping-table__error">` + statusErr + `</td>
                        </tr>
                    </tbody>
                </table>
            </div>
        </section>

        <section class="ping-section">
            <header class="ping-section__header">
                <h2 class="ping-section__title">About</h2>
            </header>
            <div class="ping-section__body">
                <p class="ping-info">This page checks connectivity to services used by the reporting system.</p>
                <ul class="ping-list">
                    <li><strong>Gotenberg</strong> - PDF generation engine for report exports</li>
                </ul>
            </div>
        </section>
    </main>
</body>
</html>`
	_, _ = w.Write([]byte(html))
}

func (h *Handler) sample(w http.ResponseWriter, r *http.Request) {
	html := "" +
		"<html><head><title>Odyssey Report</title></head><body>" +
		"<h1>Odyssey ERP</h1><p>Generated at " + time.Now().Format(time.RFC1123) + "</p>" +
		"</body></html>"
	pdf, err := h.client.RenderHTML(r.Context(), html)
	if err != nil {
		h.logger.Error("render sample pdf", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename=sample.pdf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

// Documents reads what the printed documents show.
type Documents interface {
	// StockCard returns the movements of a product in a warehouse of a company, the latest at the
	// end, shared.ErrNotFound when the company has no such warehouse or product.
	StockCard(ctx context.Context, companyID, warehouseID, productID int64, from, to time.Time) (StockCard, error)
	// Receipt returns a goods receipt of a company by its number, or shared.ErrNotFound.
	Receipt(ctx context.Context, companyID int64, number string) (Receipt, error)
}

// StockCard is what a stock card shows.
type StockCard struct {
	Company, Warehouse, Product string
	From, To                    time.Time
	Entries                     []StockEntry
	More                        bool // there are earlier movements that are not shown
}

// StockEntry is a movement on a stock card.
type StockEntry struct {
	Code, Type, Note                    string
	PostedAt                            time.Time
	QtyIn, QtyOut, BalanceQty, UnitCost float64
}

// Receipt is what a goods receipt shows. Quantities and costs are texts, as on its page.
type Receipt struct {
	Company, Number, Status, Supplier, Warehouse, Order, Currency, Note string
	ReceivedAt                                                          time.Time
	Lines                                                               []ReceiptLine
}

// ReceiptLine is an item of a goods receipt.
type ReceiptLine struct{ Product, Quantity, Unit, UnitCost string }

// midnight is the moment at which a day begins here; a day alone is midnight in UTC.
func midnight(day time.Time) time.Time {
	if day.IsZero() {
		return day
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.Local)
}

func (h *Handler) stockCardPDF(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	warehouseID, _ := strconv.ParseInt(q.Get("warehouse_id"), 10, 64)
	productID, _ := strconv.ParseInt(q.Get("product_id"), 10, 64)
	from, fromErr := shared.DayOr(q.Get("from"), time.Time{})
	to, toErr := shared.DayOr(q.Get("to"), time.Time{})
	if err := errors.Join(fromErr, toErr); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, shared.UserSafeMessage(shared.ErrInvalidDay))
		return
	}
	company, _ := shared.CompanyIDFromContext(r.Context())
	card, err := h.documents.StockCard(r.Context(), company, warehouseID, productID, midnight(from), midnight(to))
	h.print(w, r, "stock_card_pdf.html", "stock-card.pdf", card, err)
}

func (h *Handler) grnPDF(w http.ResponseWriter, r *http.Request) {
	company, _ := shared.CompanyIDFromContext(r.Context())
	receipt, err := h.documents.Receipt(r.Context(), company, strings.TrimSpace(r.URL.Query().Get("number")))
	h.print(w, r, "grn_pdf.html", "grn.pdf", receipt, err)
}

// print answers with a document, or says why there is none.
func (h *Handler) print(w http.ResponseWriter, r *http.Request, template, file string, document any, err error) {
	if errors.Is(err, shared.ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	buf := &bytes.Buffer{}
	if err == nil && h.templates == nil {
		err = errors.New("report: templates are missing")
	}
	if err == nil {
		err = h.templates.ExecuteTemplate(buf, "reports/"+template, view.TemplateData{Data: document})
	}
	if err != nil {
		h.logger.Error("prepare report", slog.String("report", file), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	pdf, err := h.client.RenderHTML(r.Context(), buf.String())
	if err != nil {
		h.logger.Error("render report", slog.String("report", file), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusBadGateway, "")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline; filename="+file)
	_, _ = w.Write(pdf)
}
