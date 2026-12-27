package modules

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Page is where a company chooses what it uses.
const Page = "/settings/modules"

type offKey struct{}

// Gate refuses the pages of what the company of a request has switched off. If that cannot be read, nothing is hidden: it
// is no right, and the pages ask for those themselves.
func (s *Store) Gate(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			off := sync.OnceValue(func() Off {
				sess := shared.SessionFromContext(ctx)
				if sess == nil || sess.User() == "" {
					return nil
				}
				company, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
				if company <= 0 {
					return nil
				}
				off, err := s.Off(ctx, company)
				if err != nil && logger != nil {
					logger.Warn("modules of the company", slog.Any("error", err))
				}
				return off
			})
			if m, ok := Of(r.URL.Path); ok && slices.Contains(off(), m.Key) {
				a, b := names([]string{m.Key})
				shared.WriteHTTPError(w, http.StatusNotFound, "Perusahaan ini tidak memakai "+a+" / This company does not use "+b)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, offKey{}, off)))
		})
	}
}

// Hides says whether the company of a request has switched off what an address belongs to.
func Hides(ctx context.Context, path string) bool {
	off, ok := ctx.Value(offKey{}).(func() Off)
	return ok && off().Hides(path)
}

// Handler shows the page.
type Handler struct {
	store     *Store
	logger    *slog.Logger
	templates *view.Engine
	csrf      *shared.CSRFManager
	served    func(route string) bool
}

// NewHandler returns the page for the modules that a release serves.
func NewHandler(store *Store, logger *slog.Logger, templates *view.Engine, csrf *shared.CSRFManager, served func(route string) bool) *Handler {
	return &Handler{store: store, logger: logger, templates: templates, csrf: csrf, served: served}
}

// MountRoutes registers the page below Page.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/", h.show)
	r.Post("/", h.change)
}

func (h *Handler) offered() []Module {
	return slices.DeleteFunc(slices.Clone(All), func(m Module) bool { return !h.served(m.Paths[0]) })
}

func (h *Handler) show(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	off, err := h.store.Off(r.Context(), identity.CompanyID)
	if err != nil {
		h.logger.Error("list modules", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	type row struct {
		Module
		On bool
	}
	var rows []row
	for _, m := range h.offered() {
		rows = append(rows, row{m, !slices.Contains(off, m.Key)})
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	if err := h.templates.Render(w, "pages/settings_modules.html", view.TemplateData{Title: "Modul perusahaan / Modules of the company", CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: "/masterdata/companies", Data: map[string]any{"Modules": rows}}); err != nil {
		h.logger.Error("render modules", slog.Any("error", err))
	}
}

func (h *Handler) change(w http.ResponseWriter, r *http.Request) {
	identity, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	key, on := r.PostFormValue("module"), r.PostFormValue("on") == "true"
	flash := shared.FlashMessage{Kind: "success", Message: "Perubahan disimpan / The change was saved"}
	err := error(shared.ErrNotFound)
	if slices.ContainsFunc(h.offered(), func(m Module) bool { return m.Key == key }) {
		err = h.store.Switch(r.Context(), identity.CompanyID, identity.UserID, key, on)
	}
	if err != nil {
		h.logger.Warn("switch a module", slog.String("module", key), slog.Any("error", err))
		flash = shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(flash)
	}
	http.Redirect(w, r, Page, http.StatusSeeOther)
}
