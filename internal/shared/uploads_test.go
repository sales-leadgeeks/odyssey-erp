package shared

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUploadsAreLimitedAndLeaveNothing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	form := func(size int) (*bytes.Buffer, string) {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		part, err := w.CreateFormFile("file", "x.txt")
		require.NoError(t, err)
		_, _ = part.Write(make([]byte, size))
		require.NoError(t, w.Close())
		return &body, w.FormDataContentType()
	}
	var seen int
	server := httptest.NewServer(LimitUploads(200 << 10)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, "another request"))
		if err := r.ParseMultipartForm(1); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer RemoveUploads(r)
		files, _ := os.ReadDir(dir)
		seen = len(files)
	})))
	defer server.Close()
	send := func(size int, announced bool) int {
		body, contentType := form(size)
		var reader io.Reader = body
		if !announced {
			reader = io.MultiReader(body)
		}
		res, err := http.Post(server.URL, contentType, reader)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}
	require.Equal(t, http.StatusOK, send(100<<10, true))
	require.Equal(t, 1, seen, "the form was large enough for a file")
	require.Equal(t, http.StatusRequestEntityTooLarge, send(300<<10, true))
	require.Equal(t, http.StatusBadRequest, send(300<<10, false))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}
