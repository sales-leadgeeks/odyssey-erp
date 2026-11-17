//go:build production || pdf

package http

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGotenbergPDFClientUploadsIndexHTML(t *testing.T) {
	var gotPath, gotMethod, gotField, gotFile string
	pdf := bytes.Repeat([]byte("P"), pdfMinSizeBytes+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			for field, headers := range r.MultipartForm.File {
				for _, fh := range headers {
					gotField, gotFile = field, fh.Filename
				}
			}
		}
		_, _ = w.Write(pdf)
	}))
	defer srv.Close()

	client, err := NewPDFRenderClient(srv.URL)
	if err != nil {
		t.Fatalf("NewPDFRenderClient: %v", err)
	}
	out, err := client.RenderHTML(context.Background(), "<html>hi</html>")
	if err != nil {
		t.Fatalf("RenderHTML: %v", err)
	}
	if gotPath != "/forms/chromium/convert/html" || gotMethod != http.MethodPost {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotField != "files" || gotFile != "index.html" {
		t.Errorf("part = field %q file %q, want files/index.html", gotField, gotFile)
	}
	if !bytes.Equal(out, pdf) {
		t.Errorf("response bytes mismatch (%d bytes)", len(out))
	}
}
