package report

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRenderHTMLUploadsIndexHTML(t *testing.T) {
	var (
		gotPath, gotMethod, gotField, gotFile, gotBody string
		parseErr                                       error
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		if parseErr = r.ParseMultipartForm(1 << 20); parseErr == nil {
			for field, headers := range r.MultipartForm.File {
				for _, fh := range headers {
					gotField, gotFile = field, fh.Filename
					f, err := fh.Open()
					if err == nil {
						b, _ := io.ReadAll(f)
						_ = f.Close()
						gotBody = string(b)
					}
				}
			}
		}
		_, _ = w.Write([]byte("%PDF-fake"))
	}))
	defer srv.Close()

	out, err := NewClient(srv.URL).RenderHTML(context.Background(), "<html>hi</html>")
	if err != nil {
		t.Fatalf("RenderHTML: %v", err)
	}
	if parseErr != nil {
		t.Fatalf("parse multipart: %v", parseErr)
	}
	if gotPath != "/forms/chromium/convert/html" {
		t.Errorf("path = %q", gotPath)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q", gotMethod)
	}
	if gotField != "files" {
		t.Errorf("field = %q, want files", gotField)
	}
	if gotFile != "index.html" {
		t.Errorf("filename = %q, want index.html", gotFile)
	}
	if gotBody != "<html>hi</html>" {
		t.Errorf("body = %q", gotBody)
	}
	if string(out) != "%PDF-fake" {
		t.Errorf("response = %q", out)
	}
}

func TestRenderHTMLSaysWhatWasWrong(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Invalid form data: "+strings.Repeat("x", 5000), http.StatusBadRequest)
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL).RenderHTML(context.Background(), "<html></html>")
	if err == nil || !strings.Contains(err.Error(), "status 400") || !strings.Contains(err.Error(), "Invalid form data") || len(err.Error()) > 700 {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderHTMLRefusesWhatIsNoPDF(t *testing.T) {
	for _, answer := range []string{"", "<html>Sign in</html>"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
		pdf, err := NewClient(srv.URL).RenderHTML(context.Background(), "<p>x</p>")
		srv.Close()
		if err == nil || pdf != nil {
			t.Errorf("answer %q was handed out as a PDF", answer)
		}
	}
}
