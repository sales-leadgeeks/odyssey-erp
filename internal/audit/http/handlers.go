package audithttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/audit"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const (
	defaultPageSize   = 20
	maxPageSize       = 50
	defaultDateRange  = 7 * 24 * time.Hour
	maxDateRangeHours = 24 * 90
)

// TimelineService defines the business contract for timeline data.
type TimelineService interface {
	Timeline(ctx context.Context, filters audit.TimelineFilters) (audit.Result, error)
	Export(ctx context.Context, filters audit.TimelineFilters, limit int) ([]audit.TimelineRow, error)
}

// Exporter writes audit timeline exports.
type Exporter interface {
	WriteCSV(rows []audit.TimelineRow) ([]byte, error)
	RenderPDF(ctx context.Context, vm audit.ViewModel) ([]byte, error)
}

// RBACService resolves permissions for the current user.
type RBACService interface {
	EffectivePermissions(ctx context.Context, userID int64) ([]string, error)
}

// Handler menangani permintaan audit timeline.
type Handler struct {
	logger    *slog.Logger
	service   TimelineService
	exporter  Exporter
	templates *view.Engine
	rbac      RBACService
	now       func() time.Time
}

// NewHandler membuat handler audit baru.
func NewHandler(logger *slog.Logger, service TimelineService, templates *view.Engine, exporter Exporter, rbac RBACService) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		logger:    logger,
		service:   service,
		exporter:  exporter,
		templates: templates,
		rbac:      rbac,
		now:       time.Now,
	}
}

func (h *Handler) handleTimeline(w http.ResponseWriter, r *http.Request) {
	if h.templates == nil || h.service == nil {
		http.Error(w, http.StatusText(http.StatusNotImplemented), http.StatusNotImplemented)
		return
	}

	sess := shared.SessionFromContext(r.Context())
	if err := h.authorize(r.Context(), sess, shared.PermFinanceAuditView); err != nil {
		h.respondAuthError(w, err)
		return
	}
	companyID, ok := requireCompany(w, sess)
	if !ok {
		return
	}

	filters, err := h.parseFilters(r)
	if err != nil {
		h.handleFilterError(w, err)
		return
	}
	filters.CompanyID = companyID
	if filters.Installation && !mdshared.ScopeFrom(r.Context()).Shared {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	result, err := h.service.Timeline(r.Context(), filters)
	if err != nil {
		h.handleQueryError(w, "load audit timeline", err)
		return
	}

	vm := h.buildViewModel(filters, result)
	vm.Filters.MayChoose = mdshared.ScopeFrom(r.Context()).Shared
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	data := view.TemplateData{
		Title:       "Audit Timeline",
		CSRFToken:   shared.CSRFTokenFromContext(r.Context()),
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        vm,
	}
	if err := h.templates.Render(w, "pages/finance/audit_timeline.html", data); err != nil {
		h.handleServerError(w, "render audit timeline", err)
	}
}

func (h *Handler) handleExport(w http.ResponseWriter, r *http.Request) {
	if h.exporter == nil || h.service == nil {
		http.Error(w, http.StatusText(http.StatusNotImplemented), http.StatusNotImplemented)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	if err := h.authorize(r.Context(), sess, shared.PermFinanceInsightsExport); err != nil {
		h.respondAuthError(w, err)
		return
	}
	companyID, ok := requireCompany(w, sess)
	if !ok {
		return
	}
	filters, err := h.parseFilters(r)
	if err != nil {
		h.handleFilterError(w, err)
		return
	}
	filters.CompanyID = companyID
	if filters.Installation && !mdshared.ScopeFrom(r.Context()).Shared {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	rows, err := h.service.Export(r.Context(), filters, audit.MaxCSVRows+1)
	if err != nil {
		h.handleQueryError(w, "export audit timeline", err)
		return
	}
	if len(rows) > audit.MaxCSVRows {
		// A file that silently lacks rows would pass for the whole trail.
		http.Error(w, fmt.Sprintf("Lebih dari %[1]d baris: persempit tanggal atau saringan / More than %[1]d rows: choose fewer days or filter", audit.MaxCSVRows), http.StatusUnprocessableEntity)
		return
	}
	csvBytes, err := h.exporter.WriteCSV(rows)
	if err != nil {
		h.handleServerError(w, "encode csv", err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\"audit-timeline.csv\"")
	if _, err := w.Write(csvBytes); err != nil {
		h.logger.Warn("write csv", slog.Any("error", err))
	}
}

func (h *Handler) handlePDF(w http.ResponseWriter, r *http.Request) {
	if h.exporter == nil || h.service == nil {
		http.Error(w, http.StatusText(http.StatusNotImplemented), http.StatusNotImplemented)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	if err := h.authorize(r.Context(), sess, shared.PermFinanceInsightsExport); err != nil {
		h.respondAuthError(w, err)
		return
	}
	companyID, ok := requireCompany(w, sess)
	if !ok {
		return
	}
	filters, err := h.parseFilters(r)
	if err != nil {
		h.handleFilterError(w, err)
		return
	}
	filters.CompanyID = companyID
	if filters.Installation && !mdshared.ScopeFrom(r.Context()).Shared {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	// One row past the cap tells RenderPDF that the timeline was cut.
	rows, err := h.service.Export(r.Context(), filters, audit.MaxPDFRows+1)
	if err != nil {
		h.handleQueryError(w, "export pdf data", err)
		return
	}
	vm := h.buildViewModel(filters, audit.Result{Rows: rows, Paging: audit.PagingInfo{Page: 1, PageSize: len(rows)}})
	pdfBytes, err := h.exporter.RenderPDF(r.Context(), vm)
	if err != nil {
		switch {
		case errors.Is(err, audit.ErrPDFUnavailable):
			http.Error(w, "Layanan PDF belum tersedia", http.StatusServiceUnavailable)
		case errors.Is(err, audit.ErrPDFConversion):
			h.logger.Error("convert audit timeline pdf", slog.Any("error", err))
			http.Error(w, "Gagal membuat PDF audit timeline", http.StatusBadGateway)
		default:
			h.handleServerError(w, "render audit timeline pdf", err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "attachment; filename=\"audit-timeline.pdf\"")
	if _, err := w.Write(pdfBytes); err != nil {
		h.logger.Warn("write pdf", slog.Any("error", err))
	}
}

func (h *Handler) parseFilters(r *http.Request) (audit.TimelineFilters, error) {
	now := h.now()
	toStr := strings.TrimSpace(r.URL.Query().Get("to"))
	if toStr == "" {
		toStr = now.Format("2006-01-02")
	}
	toTime, err := time.ParseInLocation("2006-01-02", toStr, time.Local)
	if err != nil {
		return audit.TimelineFilters{}, validationError{field: "to"}
	}
	fromStr := strings.TrimSpace(r.URL.Query().Get("from"))
	if fromStr == "" {
		fromStr = toTime.Add(-defaultDateRange).Format("2006-01-02")
	}
	fromTime, err := time.ParseInLocation("2006-01-02", fromStr, time.Local)
	if err != nil {
		return audit.TimelineFilters{}, validationError{field: "from"}
	}
	if fromTime.After(toTime) {
		return audit.TimelineFilters{}, validationError{field: "range"}
	}
	if toTime.Sub(fromTime) > maxDateRangeHours*time.Hour {
		return audit.TimelineFilters{}, validationError{field: "range"}
	}

	page := 1
	if v := strings.TrimSpace(r.URL.Query().Get("page")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			return audit.TimelineFilters{}, validationError{field: "page"}
		}
		page = parsed
	}
	pageSize := defaultPageSize
	if v := strings.TrimSpace(r.URL.Query().Get("page_size")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			return audit.TimelineFilters{}, validationError{field: "page_size"}
		}
		if parsed > maxPageSize {
			parsed = maxPageSize
		}
		pageSize = parsed
	}

	return audit.TimelineFilters{
		Installation: r.URL.Query().Get("records") == "installation",
		From:         fromTime,
		To:           toTime,
		Actor:        strings.TrimSpace(r.URL.Query().Get("actor")),
		Entity:       strings.TrimSpace(r.URL.Query().Get("entity")),
		Action:       strings.TrimSpace(r.URL.Query().Get("action")),
		Page:         page,
		PageSize:     pageSize,
	}, nil
}

func (h *Handler) buildViewModel(filters audit.TimelineFilters, result audit.Result) audit.ViewModel {
	rows := make([]audit.TimelineRow, len(result.Rows))
	copy(rows, result.Rows)
	return audit.ViewModel{
		Filters: audit.FiltersViewModel{
			From:         filters.From,
			To:           filters.To,
			Actor:        filters.Actor,
			Entity:       filters.Entity,
			Action:       filters.Action,
			Installation: filters.Installation,
		},
		Rows:   rows,
		Paging: result.Paging,
	}
}

func (h *Handler) authorize(ctx context.Context, sess *shared.Session, perm string) error {
	if h.rbac == nil {
		return fmt.Errorf("audit: rbac not configured")
	}
	if sess == nil {
		return errPermissionDenied
	}
	userIDStr := strings.TrimSpace(sess.User())
	if userIDStr == "" {
		return errPermissionDenied
	}
	userID, err := strconv.ParseInt(userIDStr, 10, 64)
	if err != nil {
		return errPermissionDenied
	}
	perms, err := h.rbac.EffectivePermissions(ctx, userID)
	if err != nil {
		return err
	}
	required := strings.ToLower(strings.TrimSpace(perm))
	for _, granted := range perms {
		if strings.EqualFold(granted, required) {
			return nil
		}
	}
	return errPermissionDenied
}

// requireCompany returns the session's active company. The company only ever
// comes from the session, never from the query string or form. Without a
// positive company it writes 403 and returns false, before any timeline query
// (the same rule as reportScope in internal/accounting/handler.go).
func requireCompany(w http.ResponseWriter, sess *shared.Session) (int64, bool) {
	var companyID int64
	if sess != nil {
		companyID, _ = strconv.ParseInt(strings.TrimSpace(sess.Get("company_id")), 10, 64)
	}
	if companyID <= 0 {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return 0, false
	}
	return companyID, true
}

// handleQueryError maps audit.ErrCompanyRequired to 403 as a second line of
// defence behind requireCompany; any other error is a 500.
func (h *Handler) handleQueryError(w http.ResponseWriter, message string, err error) {
	if errors.Is(err, audit.ErrCompanyRequired) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	h.handleServerError(w, message, err)
}

func (h *Handler) respondAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, errPermissionDenied) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	h.handleServerError(w, "authorize", err)
}

func (h *Handler) handleFilterError(w http.ResponseWriter, err error) {
	var v validationError
	if errors.As(err, &v) {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	h.handleServerError(w, "validate filters", err)
}

func (h *Handler) handleServerError(w http.ResponseWriter, message string, err error) {
	if h.logger != nil {
		h.logger.Error(message, slog.Any("error", err))
	}
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

type validationError struct {
	field string
}

func (validationError) Error() string {
	return "validation failed"
}

var errPermissionDenied = errors.New("audit: permission denied")

// no additional helpers
