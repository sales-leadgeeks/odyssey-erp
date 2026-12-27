// Package attachments puts files on business records: one handler for all of them, and a table of their kinds. The files
// are documents (package documents), with their rules for uploads, retention and legal holds. Who may see or change them
// is decided by the record, and not by the rights of the library.
package attachments

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var errNoReason = errors.New("attachments: a file leaves a record that is no draft without a reason")

func init() {
	shared.RegisterUserSafeMessage(errNoReason, "Tuliskan alasannya: catatan ini bukan draf lagi / Say why: this record is no longer a draft")
}

// Handler serves the files of records.
type Handler struct {
	logger    *slog.Logger
	pool      *pgxpool.Pool
	documents *documents.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
}

// NewHandler builds a Handler.
func NewHandler(logger *slog.Logger, pool *pgxpool.Pool, service *documents.Service, templates *view.Engine, csrf *shared.CSRFManager, rights rbac.Middleware) *Handler {
	return &Handler{logger, pool, service, templates, csrf, rights}
}

// MountRoutes mounts /files. Each kind asks for its own rights: see found.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Use(rbac.ScopedRoute)
	r.Get("/{kind}/{id}", h.page)
	r.Post("/{kind}/{id}", h.attach)
	r.Get("/{kind}/{id}/{file}", h.open)
	r.Post("/{kind}/{id}/{file}/remove", h.remove)
}

// record is a record as somebody may see it.
type record struct {
	documents.Record
	kind      kind
	number    string
	draft     bool
	mayChange bool
	list      string // where the page of the files leads back to
	user      int64
}

func (r record) files() string { return "/files/" + r.kind.key + "/" + strconv.FormatInt(r.ID, 10) }

// back is the page that shows the files.
func (r record) back() string {
	if r.kind.page == "" {
		return r.files()
	}
	return r.kind.page + strconv.FormatInt(r.ID, 10) + "#files"
}

// find gives a record of the active company to somebody who may see it there.
func (h *Handler) find(r *http.Request, k kind, id int64) (found record, err error) {
	who, ok := shared.IdentityFromContext(r.Context())
	granted, err := h.rbac.Granted(r.WithContext(rbac.InCompany(r.Context())))
	if !ok || errors.Is(err, rbac.ErrNoRequestUser) {
		return found, shared.ErrForbidden
	}
	if err != nil {
		return found, err
	}
	held := func(right string) bool {
		return slices.ContainsFunc(granted, func(p string) bool { return strings.EqualFold(p, right) })
	}
	sees := slices.IndexFunc(k.see, held)
	if sees < 0 {
		return found, shared.ErrForbidden
	}
	found = record{Record: documents.Record{CompanyID: who.CompanyID, Kind: k.key, ID: id, Entity: k.entity}, kind: k, mayChange: slices.ContainsFunc(k.change, held), user: who.UserID}
	if k.page == "" {
		found.list = k.lists[sees]
	}
	err = h.pool.QueryRow(r.Context(), k.find, id, who.CompanyID).Scan(&found.number, &found.draft)
	if err == nil && k.narrows != "" {
		var listed, change bool
		err = h.pool.QueryRow(r.Context(), k.narrows, id, who.CompanyID, who.UserID).Scan(&listed, &change)
		if err == nil && sees > 0 && !listed {
			err = shared.ErrNotFound
		}
		found.mayChange = found.mayChange && change
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = shared.ErrNotFound
	}
	return found, err
}

// named is the record of the address. It has answered the request if ok is false.
func (h *Handler) named(w http.ResponseWriter, r *http.Request, change bool) (found record, ok bool) {
	i := slices.IndexFunc(kinds, func(k kind) bool { return k.key == chi.URLParam(r, "kind") })
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if i < 0 || id <= 0 {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return found, false
	}
	found, err := h.find(r, kinds[i], id)
	if change && !found.mayChange && (err == nil || errors.Is(err, shared.ErrNotFound)) { // nor of what is not there
		err = shared.ErrForbidden
	}
	switch {
	case err == nil:
		return found, true
	case errors.Is(err, shared.ErrForbidden):
		shared.WriteHTTPError(w, http.StatusForbidden, "")
	case errors.Is(err, shared.ErrNotFound):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	default:
		h.fails(w, r, err)
	}
	return found, false
}

func (h *Handler) fails(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.ErrorContext(r.Context(), "files of a record", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// OnPages gives the pages of records their files, when they ask for them (view.TemplateData.Files).
func (h *Handler) OnPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, k := range kinds {
			for _, page := range []string{k.page, "/files/" + k.key + "/"} {
				rest, fits := strings.CutPrefix(r.URL.Path, page)
				if id, err := strconv.ParseInt(rest, 10, 64); page != "" && fits && err == nil {
					w = &pageWriter{w, sync.OnceValue(func() *view.Files { return h.files(r, k, id) })}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

type pageWriter struct {
	http.ResponseWriter
	files func() *view.Files
}

func (w *pageWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Files is read by internal/view.
func (w *pageWriter) Files() *view.Files { return w.files() }

func (h *Handler) files(r *http.Request, k kind, id int64) *view.Files {
	record, err := h.find(r, k, id)
	if errors.Is(err, shared.ErrForbidden) || errors.Is(err, shared.ErrNotFound) {
		return nil
	}
	files := &view.Files{Action: record.files(), MayChange: record.mayChange, NeedsReason: !record.draft}
	if err == nil {
		err = h.fill(r.Context(), record, files)
	}
	if err != nil { // the page of the record is as good without them
		h.logger.ErrorContext(r.Context(), "files of a record", slog.String("path", r.URL.Path), slog.Any("error", err))
		return &view.Files{Failed: true}
	}
	return files
}

func (h *Handler) fill(ctx context.Context, record record, files *view.Files) error {
	attached, err := h.documents.AttachedTo(ctx, record.Record)
	for _, one := range attached {
		files.Items = append(files.Items, view.File(one))
	}
	if err != nil || !record.mayChange {
		return err
	}
	files.Megabytes = h.documents.UploadMegabytes(0)
	classes, err := h.documents.ListClassifications(ctx, record.CompanyID)
	for _, class := range classes {
		if class.Active {
			files.Classifications = append(files.Classifications, view.FileClass{ID: class.ID, Name: class.Name})
		}
	}
	return err
}

// page shows the files of a record that has no page of its own.
func (h *Handler) page(w http.ResponseWriter, r *http.Request) {
	record, ok := h.named(w, r, false)
	if !ok {
		return
	}
	if record.kind.page != "" {
		http.Redirect(w, r, record.back(), http.StatusSeeOther)
		return
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	data := view.TemplateData{Title: "Berkas / Files", CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: record.list, Data: map[string]any{"Kind": record.kind.name, "Number": record.number, "List": record.list}}
	if err := h.templates.Render(w, "pages/documents/files.html", data); err != nil {
		h.fails(w, r, err)
	}
}

func (h *Handler) attach(w http.ResponseWriter, r *http.Request) {
	record, ok := h.named(w, r, true)
	if !ok {
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		h.tell(w, r, record, "danger", "Pilih berkasnya / Choose the file")
		return
	}
	defer func() { _ = file.Close() }()
	class, _ := strconv.ParseInt(r.PostFormValue("classification_id"), 10, 64)
	kindOfFile := header.Header.Get("Content-Type")
	if kindOfFile == "" {
		kindOfFile = "application/octet-stream"
	}
	err = h.documents.Attach(shared.OnceOnly(r, "files.attach"), record.Record, record.user, class, header.Filename, kindOfFile, header.Size, file)
	h.outcome(w, r, record, "Berkas dilampirkan / The file is attached", err)
}

func (h *Handler) open(w http.ResponseWriter, r *http.Request) {
	record, ok := h.named(w, r, false)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "file"), 10, 64)
	address := r.RemoteAddr
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	content, name, contentType, err := h.documents.OpenAttached(r.Context(), record.Record, id, record.user, address, r.UserAgent())
	switch {
	case errors.Is(err, documents.ErrAttachedGone):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	case errors.Is(err, documents.ErrDisposed):
		shared.WriteHTTPError(w, http.StatusGone, shared.UserSafeMessage(err))
		return
	case err != nil:
		h.fails(w, r, err)
		return
	}
	defer func() { _ = content.Close() }()
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, content); err != nil {
		h.logger.WarnContext(r.Context(), "send the file of a record", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
}

func (h *Handler) remove(w http.ResponseWriter, r *http.Request) {
	record, ok := h.named(w, r, true)
	if !ok {
		return
	}
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	if reason == "" && !record.draft {
		h.outcome(w, r, record, "", errNoReason)
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "file"), 10, 64)
	fate, err := h.documents.Detach(r.Context(), record.Record, id, record.user, reason)
	message := "Berkas dilepas dan dihapus / The file was taken off and deleted"
	switch fate {
	case documents.FileGone:
		message = "Berkas dilepas; isinya sudah dimusnahkan sebelumnya / The file was taken off; it had been disposed of before"
	case documents.FileKept:
		message = "Berkas dilepas dari catatan ini dan tetap disimpan / The file was taken off this record and is still kept"
	}
	h.outcome(w, r, record, message, err)
}

func (h *Handler) outcome(w http.ResponseWriter, r *http.Request, record record, success string, err error) {
	if err != nil {
		h.logger.WarnContext(r.Context(), "file of a record refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		h.tell(w, r, record, "danger", shared.UserSafeMessage(err))
		return
	}
	h.tell(w, r, record, "success", success)
}

func (h *Handler) tell(w http.ResponseWriter, r *http.Request, record record, flavour, message string) {
	shared.SessionFromContext(r.Context()).AddFlash(shared.FlashMessage{Kind: flavour, Message: message})
	http.Redirect(w, r, record.back(), http.StatusSeeOther)
}
