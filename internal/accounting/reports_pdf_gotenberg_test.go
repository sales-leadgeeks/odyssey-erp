package accounting

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/report"
)

// gotenbergTestClient returns a real report.Client for the Gotenberg named by
// ODYSSEY_GOTENBERG_TEST_URL. The test is skipped unless the variable is set
// and its host is loopback, so it never talks to a non-local service.
func gotenbergTestClient(t *testing.T) *report.Client {
	t.Helper()
	raw := os.Getenv("ODYSSEY_GOTENBERG_TEST_URL")
	if raw == "" {
		t.Skip("ODYSSEY_GOTENBERG_TEST_URL not set; skipping real Gotenberg render test")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Skipf("ODYSSEY_GOTENBERG_TEST_URL %q is not a valid URL: %v; skipping", raw, err)
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		t.Skipf("ODYSSEY_GOTENBERG_TEST_URL host %q is not loopback (localhost, 127.0.0.1, ::1); skipping", u.Hostname())
	}
	return report.NewClient(raw)
}

// TestGotenbergReportPDFs renders the three statement PDFs through a real
// Gotenberg and checks each response is a real PDF.
func TestGotenbergReportPDFs(t *testing.T) {
	client := gotenbergTestClient(t)
	for _, rc := range pdfRoutes() {
		t.Run(rc.name, func(t *testing.T) {
			h := pdfTestHandler(t, &pdfRepo{}, client)
			req := httptest.NewRequest(http.MethodGet, rc.path+"?period=2026-04", nil).WithContext(sessionContext(t, "7", "5"))
			rec := httptest.NewRecorder()
			rc.handler(h)(rec, req)
			body, _ := io.ReadAll(rec.Result().Body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %q", rec.Code, body)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
				t.Fatalf("Content-Type = %q", got)
			}
			if !bytes.HasPrefix(body, []byte("%PDF-")) || len(body) <= 1000 {
				t.Fatalf("not a PDF: len=%d prefix=%q", len(body), body[:min(len(body), 16)])
			}
			t.Logf("%s: %d PDF bytes", rc.name, len(body))
		})
	}
}
