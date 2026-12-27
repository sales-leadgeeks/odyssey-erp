package ar

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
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

// TestGotenbergCreditNotePDF renders an AR credit note through a real
// Gotenberg.
func TestGotenbergCreditNotePDF(t *testing.T) {
	renderer, err := NewCreditNotePDFRenderer(gotenbergTestClient(t), letterhead.Head{Name: "PT Contoh"})
	if err != nil {
		t.Fatalf("new renderer: %v", err)
	}
	note := ARCreditNoteWithDetails{
		ARCreditNote: ARCreditNote{
			Number:        "CN-0001",
			CustomerName:  "PT Contoh",
			InvoiceNumber: "INV-0001",
			Reason:        "Returned goods",
			Currency:      "IDR",
			Subtotal:      200,
			TaxAmount:     22,
			Total:         222,
		},
		Lines: []ARCreditNoteLine{{Description: "Widget", Quantity: 2, UnitPrice: 100, Subtotal: 200, TaxAmount: 22, Total: 222}},
	}
	pdf, err := renderer.Render(context.Background(), 1, note)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) || len(pdf) <= 1000 {
		t.Fatalf("not a PDF: len=%d prefix=%q", len(pdf), pdf[:min(len(pdf), 16)])
	}
	t.Logf("credit note: %d PDF bytes", len(pdf))
}
