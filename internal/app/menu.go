package app

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
)

// menuViewer lets the pages leave out of their menu what the user may not open. The permissions are read when
// a page asks for them, once for each request. If they cannot be read, the menu shows everything: it is a
// convenience, and the routes ask themselves.
func menuViewer(permissions rbac.Middleware, inCompany bool, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			next.ServeHTTP(&viewerWriter{ResponseWriter: w, hides: func(path string) bool { return modules.Hides(ctx, path) }, granted: sync.OnceValues(func() ([]string, error) {
				if permissions.Service == nil {
					return nil, rbac.ErrNoRequestUser
				}
				if inCompany {
					r = r.WithContext(rbac.InCompany(r.Context()))
				}
				granted, err := permissions.Granted(r)
				if errors.Is(err, rbac.ErrNoRequestUser) {
					return nil, nil // or no company, where that counts
				}
				if err != nil && logger != nil {
					logger.Warn("permissions for the menu", slog.Any("error", err))
				}
				return granted, err
			})}, r)
		})
	}
}

type viewerWriter struct {
	http.ResponseWriter
	granted func() ([]string, error)
	hides   func(path string) bool
}

// Hides implements view.Viewer.
func (w *viewerWriter) Hides(path string) bool { return w.hides(path) }

// Unwrap lets http.ResponseController reach the writer below.
func (w *viewerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// May implements view.Viewer.
func (w *viewerWriter) May(opens, needs string) bool {
	if opens == "" && needs == "" {
		return true
	}
	granted, err := w.granted()
	if err != nil {
		return true
	}
	oneOf := func(list string) bool {
		return list == "" || slices.ContainsFunc(strings.Fields(list), func(one string) bool {
			return slices.ContainsFunc(granted, func(held string) bool { return strings.EqualFold(strings.TrimSpace(held), one) })
		})
	}
	return oneOf(opens) && oneOf(needs)
}
