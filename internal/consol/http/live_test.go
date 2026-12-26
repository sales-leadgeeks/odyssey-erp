//go:build live

package http

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/report"
)

// TestReportsFromGotenberg prints the three reports with the real service. Run it with
// make live-check; it needs GOTENBERG_URL.
func TestReportsFromGotenberg(t *testing.T) {
	exporter, err := newPDFExporter(slog.Default(), report.NewClient(os.Getenv("GOTENBERG_URL")))
	require.NoError(t, err)
	for page, data := range map[string]any{"consol_tb_pdf.html": ConsolTBVM{}, "consol_pl_pdf.html": ConsolPLViewModel{}, "consol_bs_pdf.html": ConsolBSViewModel{}} {
		w := httptest.NewRecorder()
		exporter.Serve(w, httptest.NewRequest("GET", "/", nil), page, "x.pdf", data)
		require.Equal(t, 200, w.Code, page)
		require.Equal(t, "%PDF-", w.Body.String()[:5], page)
	}
}
