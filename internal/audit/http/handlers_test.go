package audithttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/audit"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type stubTimelineService struct {
	result      audit.Result
	exportRows  []audit.TimelineRow
	lastFilters audit.TimelineFilters
	lastLimit   int
	calls       int
	err         error
}

func (s *stubTimelineService) Timeline(ctx context.Context, filters audit.TimelineFilters) (audit.Result, error) {
	s.calls++
	s.lastFilters = filters
	return s.result, s.err
}

func (s *stubTimelineService) Export(ctx context.Context, filters audit.TimelineFilters, limit int) ([]audit.TimelineRow, error) {
	s.calls++
	s.lastFilters = filters
	s.lastLimit = limit
	return s.exportRows, s.err
}

// withSession attaches a session for user 7 with the given active company
// (none when companyID is empty).
func withSession(req *http.Request, companyID string) *http.Request {
	sess := &shared.Session{}
	sess.SetUser("7")
	if companyID != "" {
		sess.Set("company_id", companyID)
	}
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

type stubExporter struct {
	csv []byte
}

func (s stubExporter) WriteCSV(rows []audit.TimelineRow) ([]byte, error) {
	if s.csv != nil {
		return s.csv, nil
	}
	return audit.NewExporter(nil).WriteCSV(rows)
}

func (s stubExporter) RenderPDF(ctx context.Context, vm audit.ViewModel) ([]byte, error) {
	return nil, audit.ErrPDFUnavailable
}

type stubAuditRBAC struct {
	perms []string
}

func (s stubAuditRBAC) EffectivePermissions(ctx context.Context, userID int64) ([]string, error) {
	return s.perms, nil
}

func newAuditHandler(t *testing.T, service *stubTimelineService, exporter Exporter, perms []string) *Handler {
	t.Helper()
	templates, err := view.NewEngine()
	if err != nil {
		t.Fatalf("parse templates: %v", err)
	}
	handler := NewHandler(nil, service, templates, exporter, stubAuditRBAC{perms: perms})
	handler.now = func() time.Time { return time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC) }
	return handler
}

func TestTimelineRequiresPermission(t *testing.T) {
	service := &stubTimelineService{}
	handler := newAuditHandler(t, service, stubExporter{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/finance/audit/timeline", nil)
	rr := httptest.NewRecorder()
	handler.handleTimeline(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rr.Code)
	}
}

func TestTimelineRendersRows(t *testing.T) {
	rows := []audit.TimelineRow{{At: time.Date(2024, 3, 10, 10, 0, 0, 0, time.UTC), Actor: "auditor", Action: "UPDATE", Entity: "journal_entries", EntityID: "1"}}
	service := &stubTimelineService{result: audit.Result{Rows: rows, Paging: audit.PagingInfo{Page: 1, PageSize: 20}}}
	handler := newAuditHandler(t, service, stubExporter{}, []string{shared.PermFinanceAuditView})
	req := httptest.NewRequest(http.MethodGet, "/finance/audit/timeline?from=2024-03-01&to=2024-03-15", nil)
	req = withSession(req, "1")
	rr := httptest.NewRecorder()
	handler.handleTimeline(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "auditor") {
		t.Fatalf("expected actor in response: %s", body)
	}
	if service.lastFilters.From.Format("2006-01-02") != "2024-03-01" {
		t.Fatalf("unexpected filters: %+v", service.lastFilters)
	}
}

func TestExportCSV(t *testing.T) {
	rows := []audit.TimelineRow{{Actor: "auditor"}}
	service := &stubTimelineService{exportRows: rows}
	handler := newAuditHandler(t, service, stubExporter{csv: []byte("actor")}, []string{shared.PermFinanceAuditView, shared.PermFinanceInsightsExport})
	req := httptest.NewRequest(http.MethodGet, "/finance/audit/timeline/export.csv?from=2024-03-01&to=2024-03-05", nil)
	req = withSession(req, "1")
	rr := httptest.NewRecorder()
	handler.handleExport(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ctype := rr.Header().Get("Content-Type"); !strings.Contains(ctype, "text/csv") {
		t.Fatalf("unexpected content-type: %s", ctype)
	}
}

func TestExportCSVIsWholeOrRefused(t *testing.T) {
	service := &stubTimelineService{exportRows: make([]audit.TimelineRow, audit.MaxCSVRows+1)}
	res := serveRoute(t, service, audit.NewExporter(nil), pdfPerms, "/audit/export.csv?from=2024-03-01&to=2024-03-05", "1")
	if res.Code != http.StatusUnprocessableEntity || service.lastLimit != audit.MaxCSVRows+1 {
		t.Fatalf("code %d, limit %d", res.Code, service.lastLimit)
	}
	service.exportRows = service.exportRows[1:]
	if res = serveRoute(t, service, audit.NewExporter(nil), pdfPerms, "/audit/export.csv?from=2024-03-01&to=2024-03-05", "1"); res.Code != http.StatusOK {
		t.Fatalf("code %d", res.Code)
	}
}

type fakePDFClient struct {
	pdf []byte
	err error
}

func (f fakePDFClient) RenderHTML(ctx context.Context, html string) ([]byte, error) {
	return f.pdf, f.err
}

func servePDF(t *testing.T, exporter Exporter, perms []string) *httptest.ResponseRecorder {
	t.Helper()
	service := &stubTimelineService{exportRows: []audit.TimelineRow{{Actor: "auditor", Action: "UPDATE"}}}
	return serveRoute(t, service, exporter, perms, "/audit/pdf?from=2024-03-01&to=2024-03-05", "1")
}

func serveRoute(t *testing.T, service *stubTimelineService, exporter Exporter, perms []string, target, companyID string) *httptest.ResponseRecorder {
	t.Helper()
	handler := newAuditHandler(t, service, exporter, perms)
	router := chi.NewRouter()
	handler.MountRoutes(router)
	req := withSession(httptest.NewRequest(http.MethodGet, target, nil), companyID)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

var pdfPerms = []string{shared.PermFinanceAuditView, shared.PermFinanceInsightsExport}

func TestPDFSuccess(t *testing.T) {
	exporter := audit.NewExporter(nil)
	exporter.SetPDFClient(fakePDFClient{pdf: []byte("%PDF-1.4")})
	rr := servePDF(t, exporter, pdfPerms)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if ctype := rr.Header().Get("Content-Type"); ctype != "application/pdf" {
		t.Fatalf("unexpected content-type: %s", ctype)
	}
	if rr.Body.String() != "%PDF-1.4" {
		t.Fatalf("unexpected body %q", rr.Body.String())
	}
}

func TestPDFUnavailable(t *testing.T) {
	rr := servePDF(t, audit.NewExporter(nil), pdfPerms)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rr.Code)
	}
}

func TestPDFClientFailure(t *testing.T) {
	exporter := audit.NewExporter(nil)
	exporter.SetPDFClient(fakePDFClient{err: errors.New("gotenberg down")})
	rr := servePDF(t, exporter, pdfPerms)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rr.Code)
	}
}

// Only ErrPDFConversion (PDF client / Gotenberg) maps to 502; a template or
// other render error is an internal error (500), and no client is 503.
func TestPDFRenderFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"conversion error", fmt.Errorf("%w: %w", audit.ErrPDFConversion, errors.New("gotenberg down")), http.StatusBadGateway},
		{"template error", errors.New("render audit timeline PDF: template broke"), http.StatusInternalServerError},
		{"no client", audit.ErrPDFUnavailable, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := servePDF(t, failingExporter{err: tc.err}, pdfPerms)
			if rr.Code != tc.want {
				t.Fatalf("expected %d, got %d", tc.want, rr.Code)
			}
		})
	}
}

func TestPDFFetchesOneRowPastCap(t *testing.T) {
	service := &stubTimelineService{}
	exporter := audit.NewExporter(nil)
	exporter.SetPDFClient(fakePDFClient{pdf: []byte("%PDF-1.4")})
	rr := serveRoute(t, service, exporter, pdfPerms, "/audit/pdf?from=2024-03-01&to=2024-03-05", "3")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if service.lastLimit != audit.MaxPDFRows+1 {
		t.Fatalf("expected limit %d, got %d", audit.MaxPDFRows+1, service.lastLimit)
	}
}

// Every timeline path is scoped to the session company: 403 before any
// service call without one, the session company reaches the service, and a
// company_id query parameter is ignored.
func TestTimelinePathsScopedToSessionCompany(t *testing.T) {
	newPDFExporter := func() Exporter {
		exporter := audit.NewExporter(nil)
		exporter.SetPDFClient(fakePDFClient{pdf: []byte("%PDF-1.4")})
		return exporter
	}
	paths := []struct {
		name string
		path string
	}{
		{"page", "/audit"},
		{"csv", "/audit/export.csv"},
		{"pdf", "/audit/pdf"},
	}
	for _, p := range paths {
		t.Run(p.name+" without company is 403", func(t *testing.T) {
			for _, company := range []string{"", "0", "-4", "abc"} {
				service := &stubTimelineService{}
				rr := serveRoute(t, service, newPDFExporter(), pdfPerms, p.path+"?from=2024-03-01&to=2024-03-05", company)
				if rr.Code != http.StatusForbidden {
					t.Fatalf("company %q: expected 403, got %d", company, rr.Code)
				}
				if service.calls != 0 {
					t.Fatalf("company %q: expected no service call, got %d", company, service.calls)
				}
			}
		})
		t.Run(p.name+" forged company_id ignored", func(t *testing.T) {
			service := &stubTimelineService{}
			rr := serveRoute(t, service, newPDFExporter(), pdfPerms, p.path+"?from=2024-03-01&to=2024-03-05&company_id=99", "5")
			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
			}
			if service.lastFilters.CompanyID != 5 {
				t.Fatalf("expected session company 5, got %d", service.lastFilters.CompanyID)
			}
		})
		t.Run(p.name+" ErrCompanyRequired from service is 403", func(t *testing.T) {
			service := &stubTimelineService{err: audit.ErrCompanyRequired}
			rr := serveRoute(t, service, newPDFExporter(), pdfPerms, p.path+"?from=2024-03-01&to=2024-03-05", "5")
			if rr.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d", rr.Code)
			}
		})
	}
}

func TestPDFRequiresPermission(t *testing.T) {
	exporter := audit.NewExporter(nil)
	exporter.SetPDFClient(fakePDFClient{pdf: []byte("%PDF-1.4")})
	rr := servePDF(t, exporter, []string{shared.PermFinanceAuditView})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rr.Code)
	}
}

type failingExporter struct {
	stubExporter
	err error
}

func (f failingExporter) RenderPDF(ctx context.Context, vm audit.ViewModel) ([]byte, error) {
	return nil, f.err
}
