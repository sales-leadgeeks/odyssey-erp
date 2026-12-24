//go:build live

package export

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDashboardPDFFromGotenberg renders with the real service. Run it with
// make live-check; it needs GOTENBERG_URL.
func TestDashboardPDFFromGotenberg(t *testing.T) {
	endpoint := os.Getenv("GOTENBERG_URL")
	require.NotEmpty(t, endpoint)
	pdf, err := (&PDFExporter{Endpoint: endpoint}).RenderDashboard(context.Background(), DashboardPayload{Period: "2026-01"})
	require.NoError(t, err)
	require.Equal(t, "%PDF-", string(pdf[:5]))
}
