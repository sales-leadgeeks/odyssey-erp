//go:build !production && !pdf

package http

import "log/slog"

// newPDFExporter returns none: this build cannot make PDFs.
func newPDFExporter(*slog.Logger, PDFRenderClient) (pdfExporter, error) { return nil, nil }
