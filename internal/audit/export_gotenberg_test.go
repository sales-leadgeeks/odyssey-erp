package audit

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"testing"
	"time"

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

// TestGotenbergAuditTimelinePDF renders the audit timeline through a real
// Gotenberg.
func TestGotenbergAuditTimelinePDF(t *testing.T) {
	exporter := NewExporter(nil)
	exporter.SetPDFClient(gotenbergTestClient(t))
	rows := []TimelineRow{{
		At:        time.Date(2024, 3, 10, 10, 30, 0, 0, time.UTC),
		Actor:     "auditor@example.com",
		Action:    "JOURNAL_POSTED",
		Entity:    "journal_entries",
		EntityID:  "77",
		Period:    "2024-03",
		JournalNo: "1001",
	}, {
		Actor:  "<b>second</b>",
		Action: "UPDATE",
	}}
	pdf, err := exporter.RenderPDF(context.Background(), sampleViewModel(rows))
	if err != nil {
		t.Fatalf("render pdf: %v", err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) || len(pdf) <= 1000 {
		t.Fatalf("not a PDF: len=%d prefix=%q", len(pdf), pdf[:min(len(pdf), 16)])
	}
	t.Logf("audit timeline: %d PDF bytes", len(pdf))
}
