package journals

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// MountRoutes registers the journal routes. mutationGuard is the ledger
// mutation guard (finance.gl.edit) supplied by the accounting handler; it
// protects void and reverse only. When it is nil those routes fail closed
// with 403.
func (h *Handler) MountRoutes(r chi.Router, mutationGuard func(http.Handler) http.Handler) {
	if mutationGuard == nil {
		mutationGuard = denyAll
	}
	r.Get("/", h.List)
	r.Get("/new", h.New)
	r.Post("/", h.Create)
	r.Get("/{id}", h.Show)
	r.With(mutationGuard).Post("/{id}/void", h.Void)
	r.With(mutationGuard).Post("/{id}/reverse", h.Reverse)
}

func denyAll(http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
	})
}
