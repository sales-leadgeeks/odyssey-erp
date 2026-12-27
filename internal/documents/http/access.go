package documentshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type openedKey struct{}

// openedDocument is what may found out about the path and the user.
type openedDocument struct {
	documents.Document
	version documents.DocumentVersion // if the path names one
	viewer  documents.Viewer
	granted []string
}

// opened is the document of the path, which the access entries let the user reach.
func opened(r *http.Request) documents.Document {
	return access(r).Document
}

func access(r *http.Request) openedDocument {
	found, _ := r.Context().Value(openedKey{}).(openedDocument)
	return found
}

// holds says whether somebody has one of the permissions.
func holds(granted []string, permissions ...string) bool {
	return slices.ContainsFunc(granted, func(p string) bool {
		return slices.ContainsFunc(permissions, func(want string) bool { return strings.EqualFold(p, want) })
	})
}

// may opens the document {id} for a route, and refuses it unless it belongs to the
// active company, the version {versionID} belongs to it, and its access entries
// leave the user the right. Who cannot read a document is not told that it exists.
func (h *Handler) may(right string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			viewer, granted, err := h.viewerWith(r)
			if err != nil {
				h.refuse(w, r, err)
				return
			}
			doc, err := h.service.Get(r.Context(), viewer.CompanyID, parseInt64(chi.URLParam(r, "id")))
			var version documents.DocumentVersion
			if text := chi.URLParam(r, "versionID"); err == nil && text != "" {
				if version, err = h.service.GetVersion(r.Context(), viewer.CompanyID, parseInt64(text)); err == nil && version.DocumentID != doc.ID {
					err = documents.ErrDocumentVersionNotFound
				}
			}
			if err != nil {
				h.refuse(w, r, err)
				return
			}
			for _, needed := range []string{documents.RightRead, right} {
				allowed, err := h.service.May(r.Context(), viewer, doc.ID, needed)
				if err == nil && !allowed {
					if err = documents.ErrAccessDenied; needed == documents.RightRead {
						err = documents.ErrDocumentNotFound
					}
				}
				if err != nil {
					h.refuse(w, r, err)
					return
				}
			}
			if right != documents.RightRead && doc.Status == documents.StatusArchived && h.service.Controlled() {
				h.refuse(w, r, documents.ErrArchived)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), openedKey{}, openedDocument{doc, version, viewer, granted})))
		})
	}
}

func (h *Handler) viewer(r *http.Request) (documents.Viewer, error) {
	viewer, _, err := h.viewerWith(r)
	return viewer, err
}

// viewerWith returns the user of a request with the permissions they have.
func (h *Handler) viewerWith(r *http.Request) (documents.Viewer, []string, error) {
	viewer := documents.Viewer{UserID: currentUser(r), CompanyID: currentCompany(r)}
	granted, err := h.rbac.Granted(r)
	if errors.Is(err, rbac.ErrNoRequestUser) {
		return viewer, nil, documents.ErrDocumentNotFound
	}
	viewer.Admin = holds(granted, shared.PermDocumentsAdmin)
	return viewer, granted, err
}

// refuse answers a page or a script with the reason, and goes back to the library
// after a form.
func (h *Handler) refuse(w http.ResponseWriter, r *http.Request, err error) {
	status, message := http.StatusInternalServerError, ""
	switch {
	case errors.Is(err, documents.ErrDocumentNotFound), errors.Is(err, documents.ErrDocumentVersionNotFound):
		// The same words as for a record of another company.
		if status = http.StatusNotFound; r.Method != http.MethodGet {
			message = "Dokumen tidak ditemukan / Document not found"
		}
	case errors.Is(err, documents.ErrArchived):
		status, message = http.StatusConflict, shared.UserSafeMessage(err)
	case errors.Is(err, documents.ErrAccessDenied):
		status, message = http.StatusForbidden, "Akses dokumen ini tidak mengizinkannya / The access to this document does not allow it"
	default:
		h.logger.ErrorContext(r.Context(), "document access", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
	if r.Method != http.MethodGet && status != http.StatusInternalServerError && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		h.redirectWithFlash(w, r, "/documents/library", "danger", message)
		return
	}
	shared.WriteHTTPError(w, status, message)
}

func libraryPath(id int64) string { return "/documents/library/" + strconv.FormatInt(id, 10) }

// outcome goes back to a page with what happened.
func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, path, success string, err error) {
	if err == nil {
		h.redirectWithFlash(w, r, path, "success", success)
		return
	}
	h.logger.WarnContext(r.Context(), "document change refused", slog.String("path", r.URL.Path), slog.Any("error", err))
	h.redirectWithFlash(w, r, path, "danger", shared.UserSafeMessage(err))
}

func (h *Handler) publish(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	_, err := h.service.Publish(r.Context(), doc.CompanyID, parseInt64(chi.URLParam(r, "versionID")), currentUser(r))
	h.outcome(w, r, libraryPath(doc.ID)+"/versions", "Versi terbit dan berlaku / The version is published and in force", err)
}

func (h *Handler) archive(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	archived := r.PostFormValue("action") != "restore"
	message := "Dokumen diarsipkan / The document is archived"
	if !archived {
		message = "Dokumen diaktifkan lagi / The document is back in use"
	}
	h.outcome(w, r, libraryPath(doc.ID), message, h.service.SetArchived(r.Context(), doc.CompanyID, doc.ID, currentUser(r), archived))
}

func (h *Handler) removeACL(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	h.outcome(w, r, libraryPath(doc.ID)+"/acl", "Akses dihapus / Access entry removed", h.service.RemoveEntry(r.Context(), doc.CompanyID, doc.ID, parseInt64(chi.URLParam(r, "entryID")), currentUser(r)))
}

func (h *Handler) createClassification(w http.ResponseWriter, r *http.Request) {
	megabytes, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("max_megabytes")))
	if err != nil && strings.TrimSpace(r.PostFormValue("max_megabytes")) != "" {
		h.outcome(w, r, "/documents/classifications", "", documents.ErrClassificationNew)
		return
	}
	err = h.service.AddClassification(r.Context(), currentCompany(r), currentUser(r), documents.NewClassification{
		Code: r.PostFormValue("code"), Name: r.PostFormValue("name"), Description: r.PostFormValue("description"),
		RequiresApproval: r.PostFormValue("requires_approval") != "", RequiresSignature: r.PostFormValue("requires_signature") != "",
		Extensions: strings.Split(r.PostFormValue("extensions"), ","), MaxMegabytes: megabytes,
	})
	h.outcome(w, r, "/documents/classifications", "Klasifikasi ditambahkan / Classification added", err)
}
