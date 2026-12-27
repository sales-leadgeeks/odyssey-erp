package companies

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Logo answers the picture that stands on the documents of a company.
func (h *Handler) Logo(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	logo, err := letterhead.Logo{}, h.service.MayOpen(r.Context(), id, false)
	if err == nil {
		logo, err = h.logos.Get(r.Context(), id)
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, shared.ErrNotFound) {
		internalShared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err != nil {
		h.logger.Error("get logo of company", "error", err, "id", id)
		internalShared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	w.Header().Set("Content-Type", logo.Kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	_, _ = w.Write(logo.Content)
}

// SaveLogo takes a new logo.
func (h *Handler) SaveLogo(w http.ResponseWriter, r *http.Request) {
	h.changeLogo(w, r, "Logo disimpan / The logo was saved", func(id, user int64) error {
		if err := r.ParseMultipartForm(letterhead.Largest); err != nil {
			return internalShared.NewValidationError("logo", "Pilih berkas gambar / Choose a file with the picture")
		}
		defer internalShared.RemoveUploads(r)
		file, _, err := r.FormFile("logo")
		if err != nil {
			return internalShared.NewValidationError("logo", "Pilih berkas gambar / Choose a file with the picture")
		}
		defer func() { _ = file.Close() }()
		content, err := io.ReadAll(io.LimitReader(file, letterhead.Largest+1))
		if err != nil {
			return err
		}
		logo, err := letterhead.Draw(content)
		if err != nil {
			return err
		}
		return h.logos.Save(r.Context(), id, user, logo)
	})
}

// RemoveLogo takes the logo away.
func (h *Handler) RemoveLogo(w http.ResponseWriter, r *http.Request) {
	h.changeLogo(w, r, "Logo dihapus / The logo was removed", func(id, user int64) error { return h.logos.Remove(r.Context(), id, user) })
}

func (h *Handler) changeLogo(w http.ResponseWriter, r *http.Request, done string, change func(id, user int64) error) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := h.service.MayOpen(r.Context(), id, true)
	if errors.Is(err, shared.ErrNotFound) {
		internalShared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err == nil {
		err = change(id, shared.ScopeFrom(r.Context()).UserID)
	}
	back := "/masterdata/companies/" + strconv.FormatInt(id, 10)
	if err != nil {
		h.logger.Warn("logo of company", "error", err, "id", id)
		h.redirectWithFlash(w, r, back, "error", internalShared.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, back, "success", done)
}
