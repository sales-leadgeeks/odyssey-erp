package journals

import (
	"net/http"
	"time"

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
	if h.repeats != nil {
		r.Get("/repeating", h.listRepeats)
		r.With(mutationGuard).Post("/{id}/repeat", h.onRepeat("Jurnal ini berulang setiap bulan / This journal comes again every month", func(r *http.Request, companyID, actorID, id int64) error {
			terms, err := termsOf(r)
			if err == nil {
				_, err = h.repeats.Make(r.Context(), companyID, actorID, id, terms)
			}
			return err
		}))
		r.With(mutationGuard).Post("/repeating/{id}", h.onRepeat("Perubahan disimpan / The changes were saved", func(r *http.Request, companyID, actorID, id int64) error {
			terms, err := termsOf(r)
			if err == nil {
				err = h.repeats.Change(r.Context(), companyID, actorID, id, terms)
			}
			return err
		}))
		r.With(mutationGuard).Post("/repeating/{id}/skip", h.onRepeat("Bulan ini dilewati / The month was skipped", func(r *http.Request, companyID, actorID, id int64) error {
			month, err := time.Parse("2006-01", r.PostFormValue("month"))
			if err != nil {
				return errMonthDone
			}
			return h.repeats.Skip(r.Context(), companyID, actorID, id, month, r.PostFormValue("reason"))
		}))
		r.With(mutationGuard).Post("/repeating/{id}/stop", h.onRepeat("Pengulangan dihentikan / The repetition was stopped", func(r *http.Request, companyID, actorID, id int64) error {
			return h.repeats.Stop(r.Context(), companyID, actorID, id, true)
		}))
		r.With(mutationGuard).Post("/repeating/{id}/resume", h.onRepeat("Pengulangan berjalan lagi / The repetition goes on", func(r *http.Request, companyID, actorID, id int64) error {
			return h.repeats.Stop(r.Context(), companyID, actorID, id, false)
		}))
	}
	r.Get("/{id}", h.Show)
	r.With(mutationGuard).Post("/{id}/void", h.Void)
	r.With(mutationGuard).Post("/{id}/reverse", h.Reverse)
}

func denyAll(http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
	})
}
