package shared

import (
	"log/slog"
	"mime"
	"net/http"
	"strings"
)

// LimitUploads refuses forms with files that are larger than limit bytes, before they
// are read. A body whose size is not announced is cut off there.
func LimitUploads(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if strings.HasPrefix(mediaType, "multipart/") && r.Body != nil {
				if r.ContentLength > limit {
					RefuseUpload(w)
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RefuseUpload answers a form that is too large, whose rest is not read.
func RefuseUpload(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	WriteHTTPError(w, http.StatusRequestEntityTooLarge, "Berkas terlalu besar / The file is too large")
}

// RemoveUploads deletes the temporary files of a form with files. The server only does
// so for the request it made itself, and every middleware that adds something to the
// context passes on another one, so whoever parses a form calls this.
func RemoveUploads(r *http.Request) {
	if r.MultipartForm == nil {
		return
	}
	if err := r.MultipartForm.RemoveAll(); err != nil {
		slog.WarnContext(r.Context(), "remove temporary files of an upload", slog.Any("error", err))
	}
}
