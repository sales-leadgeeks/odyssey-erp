package distribution

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// desk is what the pages of this module have in common.
type desk struct {
	logger    *slog.Logger
	rbac      rbac.Middleware
	templates *view.Engine
	csrf      *shared.CSRFManager
}

// granted says for each name whether the person has one of its permissions.
func (h desk) granted(r *http.Request, names map[string][]string) map[string]bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "distribution permissions", slog.Any("error", err))
	}
	can := make(map[string]bool, len(names))
	for name, permissions := range names {
		can[name] = slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
	}
	return can
}

func (h desk) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render distribution", slog.Any("error", err))
	}
}

// gone reports whether there is no such record, or none in this company.
func gone(err error) bool {
	return errors.Is(err, ErrTransferNotFound) || errors.Is(err, ErrLoadNotFound) || errors.Is(err, ErrRuleNotFound)
}

func (h desk) fail(w http.ResponseWriter, r *http.Request, err error) {
	if gone(err) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "distribution", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// refusal is what somebody reads about an error.
func refusal(err error) string {
	var document *documentError
	if errors.As(err, &document) {
		return document.message()
	}
	if held, ok := inventory.QualityHoldMessage(err); ok {
		return held
	}
	return shared.UserMessage(err)
}

// outcome goes to a page with what happened.
func (h desk) outcome(w http.ResponseWriter, r *http.Request, path, done string, err error) {
	if gone(err) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		h.logger.WarnContext(r.Context(), "distribution: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: refusal(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}
