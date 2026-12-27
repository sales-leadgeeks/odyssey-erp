package documentshttp

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires HTTP endpoints for Document Management.
type Handler struct {
	logger    *slog.Logger
	service   *documents.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
}

// NewHandler constructs a Handler value.
func NewHandler(logger *slog.Logger, service *documents.Service, templates *view.Engine, csrf *shared.CSRFManager, rbac rbac.Middleware, pool *pgxpool.Pool) *Handler {
	return &Handler{
		logger:    logger,
		service:   service,
		templates: templates,
		csrf:      csrf,
		rbac:      rbac,
		pool:      pool,
	}
}

// MountRoutes registers HTTP routes for Document Management.
func (h *Handler) MountRoutes(r chi.Router) {
	// Document library
	r.Route("/library", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDocumentsView))
		// may checks the access entries of a document, a permission who does what.
		read := r.With(h.may(documents.RightRead))
		r.Get("/", h.listDocuments)
		r.With(h.rbac.RequireAny(shared.PermDocumentsUpload)).Get("/new", h.newDocumentForm)
		r.With(h.rbac.RequireAny(shared.PermDocumentsUpload)).Post("/", h.createDocument)
		read.Get("/{id}", h.getDocument)
		read.Get("/{id}/versions", h.listVersions)
		read.Get("/{id}/versions/{versionID}/download", h.downloadVersion)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion), h.may(documents.RightWrite)).Post("/{id}/versions", h.createVersion)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion, shared.PermDocumentsReview), h.may(documents.RightWrite)).Post("/{id}/versions/{versionID}/submit-review", h.submitReview)
		r.With(h.rbac.RequireAny(shared.PermDocumentsReview, shared.PermDocumentsApprove), h.may(documents.RightApprove)).Post("/{id}/versions/{versionID}/review", h.recordReview)
		r.With(h.rbac.RequireAny(shared.PermDocumentsSign), h.may(documents.RightSign)).Post("/{id}/versions/{versionID}/challenge", h.createChallenge)
		r.With(h.rbac.RequireAny(shared.PermDocumentsSign), h.may(documents.RightSign)).Post("/{id}/versions/{versionID}/sign", h.signVersion)
		r.With(h.rbac.RequireAny(shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/versions/{versionID}/retention", h.applyRetention)
		read.Get("/{id}/acl", h.listACL)
		r.With(h.rbac.RequireAny(shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/acl", h.createACL)

		// Advanced Documents
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion), h.may(documents.RightWrite)).Post("/{id}/versions/{versionID}/ocr", h.processOCR)
		read.Get("/{id}/versions/{versionID}/ocr", h.readText)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion), h.may(documents.RightWrite)).Post("/{id}/sessions", h.createCollaborationSession)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion), h.may(documents.RightWrite)).Post("/{id}/sessions/{sessionID}/changes", h.recordCollaborationChange)
	})

	// The profile v0.10-core serves none of the addresses under /control.
	r.Route("/control", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDocumentsView))
		r.With(h.rbac.RequireAny(shared.PermDocumentsApprove), h.may(documents.RightApprove)).Post("/{id}/versions/{versionID}/publish", h.publish)
		r.With(h.may(documents.RightRead)).Get("/{id}/versions/{versionID}/review", h.reviewPage)
		r.With(h.following()...).With(h.may(documents.RightRead)).Get("/{id}/versions/{versionID}/live", h.live)
		r.With(h.rbac.RequireAny(shared.PermDocumentsReview, shared.PermDocumentsApprove, shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/versions/{versionID}/pass-on", h.passOn)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion, shared.PermDocumentsReview, shared.PermDocumentsApprove, shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/versions/{versionID}/comments", h.comment)
		r.With(h.rbac.RequireAny(shared.PermDocumentsVersion, shared.PermDocumentsReview, shared.PermDocumentsApprove, shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/comments/{commentID}/settle", h.settle)
		r.With(h.rbac.RequireAny(shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/archive", h.archive)
		r.With(h.rbac.RequireAny(shared.PermDocumentsAdmin), h.may(documents.RightRead)).Post("/{id}/access/{entryID}/remove", h.removeACL)
		r.With(h.rbac.RequireAny(shared.PermDocumentsAdmin)).Post("/classifications", h.createClassification)
		r.Group(func(r chi.Router) {
			r.Use(h.rbac.RequireAny(shared.PermDocumentsAdmin))
			r.Get("/retention", h.governance)
			r.Post("/retention/policies", h.addPolicy)
			r.Post("/retention/policies/{policyID}/stop", h.stopPolicy)
			r.Post("/retention/holds", h.placeHold)
			r.Post("/retention/holds/{holdID}/release", h.releaseHold)
			r.Post("/retention/decide", h.decideDisposals)
			r.Post("/retention/requests/{requestID}/reopen", h.reopenDisposal)
			r.With(h.may(documents.RightRead)).Post("/{id}/versions/{versionID}/dispose", h.proposeDisposal)
		})
	})

	r.Route("/search", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDocumentsView))
		r.Get("/", h.searchContent)
	})

	// Categories management
	r.Route("/categories", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDocumentsAdmin))
		r.Get("/", h.listCategories)
		r.Get("/new", h.newCategoryForm)
		r.Post("/", h.createCategory)
	})

	// Classifications
	r.Route("/classifications", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermDocumentsAdmin))
		r.Get("/", h.listClassifications)
	})
}

// ============================================================================
// Documents
// ============================================================================

func (h *Handler) listDocuments(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.viewer(r)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	const pageSize = 50
	query := r.URL.Query()
	page := int(min(max(parseInt64(query.Get("page")), 1), 100000))
	filter := documents.ListFilter{Viewer: viewer, CompanyID: viewer.CompanyID, Search: query.Get("q"), Limit: pageSize + 1, Offset: (page - 1) * pageSize}
	if text := query.Get("status"); text != "" {
		status := documents.NormaliseStatus(text)
		filter.Status = &status
	}
	if id := parseInt64(query.Get("category_id")); id > 0 {
		filter.CategoryID = &id
	}
	if id := parseInt64(query.Get("classification_id")); id > 0 {
		filter.ClassificationID = &id
	}
	docs, err := h.service.List(r.Context(), filter)
	refused, err := refusedSearch(err) // the page says why nothing is found
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	link := func(to int) string {
		query.Set("page", strconv.Itoa(to))
		return "?" + query.Encode()
	}
	next, previous := "", ""
	if len(docs) > pageSize {
		docs, next = docs[:pageSize], link(page+1)
	}
	if page > 1 {
		previous = link(page - 1)
	}
	categories, categoriesErr := h.service.ListCategories(r.Context(), viewer.CompanyID)
	classifications, classificationsErr := h.service.ListClassifications(r.Context(), viewer.CompanyID)
	if err := errors.Join(categoriesErr, classificationsErr); err != nil {
		h.refuse(w, r, err)
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	var found map[int64]documents.FoundIn
	if refused == "" {
		found, err = h.service.WhereFound(r.Context(), viewer.CompanyID, docs, filter.Search)
		if refused, err = refusedSearch(err); err != nil {
			h.refuse(w, r, err)
			return
		}
	}
	h.render(w, r, "pages/documents/library.html", "Dokumen / Documents", map[string]any{
		"Refused": refused, "Found": found, "Texts": h.service.ShowsTexts(),
		"MayAdd": slices.Contains(granted, shared.PermDocumentsUpload), "Admin": viewer.Admin,
		"Documents": docs, "Next": next, "Previous": previous, "Categories": categories, "Classifications": classifications,
		"Search": filter.Search, "Status": query.Get("status"), "Category": parseInt64(query.Get("category_id")), "Classification": parseInt64(query.Get("classification_id")),
		"Statuses": []documents.Status{documents.StatusDraft, documents.StatusPublished, documents.StatusArchived},
	})
}

func (h *Handler) newDocumentForm(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	if err := h.service.Prepare(r.Context(), companyID, currentUser(r)); err != nil {
		h.refuse(w, r, err)
		return
	}
	categories, categoriesErr := h.service.ListCategories(r.Context(), companyID)
	classifications, classificationsErr := h.service.ListClassifications(r.Context(), companyID)
	if err := errors.Join(categoriesErr, classificationsErr); err != nil {
		h.refuse(w, r, err)
		return
	}
	h.render(w, r, "pages/documents/document_new.html", "Dokumen baru / New document", map[string]any{
		"Categories":      categories,
		"Classifications": classifications,
	})
}

func (h *Handler) createDocument(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)

	req := documents.CreateDocumentRequest{
		CompanyID:        companyID,
		Title:            strings.TrimSpace(r.PostFormValue("title")),
		Description:      strings.TrimSpace(r.PostFormValue("description")),
		CategoryID:       parseInt64(r.PostFormValue("category_id")),
		ClassificationID: parseInt64(r.PostFormValue("classification_id")),
		OwnerID:          actorID,
		ActorID:          actorID,
	}

	doc, err := h.service.Create(r.Context(), req)
	if err != nil {
		h.logger.Warn("create document", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/documents/library/new", "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/documents/library/"+strconv.FormatInt(doc.ID, 10), "success", "Document "+doc.Number+" created")
}

func (h *Handler) getDocument(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	h.versionsPage(w, r, "pages/documents/document_detail.html", doc.Number+" – "+doc.Title)
}

func (h *Handler) listVersions(w http.ResponseWriter, r *http.Request) {
	h.versionsPage(w, r, "pages/documents/versions.html", "Versi / Versions")
}

// versionsPage shows a document with its versions, and what the user may do with
// them.
func (h *Handler) versionsPage(w http.ResponseWriter, r *http.Request, page, title string) {
	doc := opened(r)
	versions, err := h.service.Versions(r.Context(), doc.CompanyID, doc.ID, currentUser(r))
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	classification, err := h.service.GetClassification(r.Context(), doc.CompanyID, doc.ClassificationID)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	may, err := h.actions(r, doc)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	fates, err := h.service.Fates(r.Context(), doc.CompanyID, doc.ID)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	readings, err := h.service.Readings(r.Context(), doc.CompanyID, doc.ID)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	h.render(w, r, page, title, map[string]any{
		"Fates": fates, "Readings": readings, "Texts": h.service.ShowsTexts(), "ReadsTexts": h.service.ReadsTexts(),
		"Document": doc, "Versions": versions, "Classification": classification, "May": may, "Controlled": h.service.Controlled(),
	})
}

// actions says which buttons a page of the document shows.
func (h *Handler) actions(r *http.Request, doc documents.Document) (map[string]bool, error) {
	viewer, granted := access(r).viewer, access(r).granted
	may := map[string]bool{"Admin": viewer.Admin}
	for name, rule := range map[string]struct {
		right       string
		permissions []string
	}{
		"Write":   {documents.RightWrite, []string{shared.PermDocumentsVersion}},
		"Submit":  {documents.RightWrite, []string{shared.PermDocumentsVersion, shared.PermDocumentsReview}},
		"Review":  {documents.RightApprove, []string{shared.PermDocumentsReview, shared.PermDocumentsApprove}},
		"Publish": {documents.RightApprove, []string{shared.PermDocumentsApprove}},
		"Sign":    {documents.RightSign, []string{shared.PermDocumentsSign}},
	} {
		if holds(granted, rule.permissions...) {
			var err error
			if may[name], err = h.service.May(r.Context(), viewer, doc.ID, rule.right); err != nil {
				return nil, err
			}
		}
	}
	return may, nil
}

func (h *Handler) createVersion(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := opened(r).ID
	req := documents.CreateVersionRequest{
		CompanyID:   currentCompany(r),
		DocumentID:  id,
		Description: strings.TrimSpace(r.PostFormValue("description")), // used as change summary
		ActorID:     currentUser(r),
	}

	// Extract the file
	file, header, err := r.FormFile("file")
	if err != nil {
		h.logger.Warn("extract file", slog.Any("error", err))
		http.Error(w, "File upload missing or invalid", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()

	req.FileName = header.Filename
	mimeType := header.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	version, err := h.service.UploadAndCreateVersion(r.Context(), file, header.Size, mimeType, req)
	if err != nil {
		h.logger.Warn("create version", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/documents/library/"+strconv.FormatInt(id, 10), "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/documents/library/"+strconv.FormatInt(id, 10), "success",
		"Version "+strconv.Itoa(version.VersionNumber)+" created")
}

func (h *Handler) downloadVersion(w http.ResponseWriter, r *http.Request) {
	documentID := parseInt64(chi.URLParam(r, "id"))
	versionID := parseInt64(chi.URLParam(r, "versionID"))
	companyID := currentCompany(r)
	version, err := h.service.GetVersion(r.Context(), companyID, versionID)
	if err != nil {
		if errors.Is(err, documents.ErrDocumentVersionNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get version for download", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	// Another company's version, or a version of another document, is
	// indistinguishable from a missing one.
	if version.DocumentID != documentID {
		http.NotFound(w, r)
		return
	}

	reader, _, contentType, err := h.service.DownloadVersion(r.Context(), companyID, versionID, currentUser(r), clientIP(r), r.UserAgent())
	if errors.Is(err, documents.ErrDisposed) {
		shared.WriteHTTPError(w, http.StatusGone, shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.logger.Error("download version", slog.Int64("version_id", versionID), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer func() { _ = reader.Close() }()

	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := fmt.Sprintf("%s-v%d", version.DocumentNumber, version.VersionNumber)
	if version.DocumentNumber == "" {
		filename = fmt.Sprintf("document-%d-v%d", documentID, version.VersionNumber)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, reader); err != nil {
		h.logger.Warn("stream version", slog.Int64("version_id", versionID), slog.Any("error", err))
	}
}

// ============================================================================
// Review
// ============================================================================

// versionOfDocument resolves the {versionID} path parameter and checks that
// it belongs to the {id} document of the current company.
func (h *Handler) versionOfDocument(r *http.Request) (documents.DocumentVersion, bool) {
	documentID := parseInt64(chi.URLParam(r, "id"))
	version, err := h.service.GetVersion(r.Context(), currentCompany(r), parseInt64(chi.URLParam(r, "versionID")))
	if err != nil || version.DocumentID != documentID {
		return documents.DocumentVersion{}, false
	}
	return version, true
}

func (h *Handler) submitReview(w http.ResponseWriter, r *http.Request) {
	versionsPath := "/documents/library/" + chi.URLParam(r, "id") + "/versions"
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.redirectWithFlash(w, r, versionsPath, "danger", "Document version not found.")
		return
	}
	if h.service.Controlled() {
		h.askForReview(w, r, version)
		return
	}
	if _, err := h.service.SubmitForReview(r.Context(), currentCompany(r), version.ID, currentUser(r)); err != nil {
		h.logger.Warn("submit for review", slog.Int64("version_id", version.ID), slog.Any("error", err))
		h.redirectWithFlash(w, r, versionsPath, "danger", reviewErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, versionsPath, "success", "Version "+strconv.Itoa(version.VersionNumber)+" submitted for review")
}

func (h *Handler) recordReview(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	versionsPath := "/documents/library/" + chi.URLParam(r, "id") + "/versions"
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.redirectWithFlash(w, r, versionsPath, "danger", "Document version not found.")
		return
	}
	req := documents.ReviewDecisionRequest{
		CompanyID:         currentCompany(r),
		DocumentVersionID: version.ID,
		StepID:            parseInt64(r.PostFormValue("step_id")),
		ReviewerID:        currentUser(r),
		Decision:          r.PostFormValue("decision"),
		Comments:          strings.TrimSpace(r.PostFormValue("comments")),
	}
	decision, err := h.service.RecordReviewDecision(r.Context(), req)
	if h.service.Controlled() {
		message := "Persetujuan Anda dicatat / Your approval is recorded"
		if decision.Decision == "REJECTED" {
			message = "Permintaan perubahan dicatat / Your request for changes is recorded"
		}
		h.outcome(w, r, reviewPath(version), message, err)
		return
	}
	if err != nil {
		h.logger.Warn("record review decision", slog.Int64("version_id", version.ID), slog.Any("error", err))
		h.redirectWithFlash(w, r, versionsPath, "danger", reviewErrorMessage(err))
		return
	}
	h.redirectWithFlash(w, r, versionsPath, "success", "Review decision "+decision.Decision+" recorded")
}

func reviewErrorMessage(err error) string {
	switch {
	case errors.Is(err, documents.ErrReviewAlreadyDecided):
		return "You have already recorded a decision on this review step."
	case errors.Is(err, documents.ErrReviewInProgress):
		return "This version has already been submitted for review."
	case errors.Is(err, documents.ErrReviewNotOpen):
		return "This version is not open for that review action."
	case errors.Is(err, documents.ErrInvalidReviewDecision), errors.Is(err, documents.ErrReviewStepNotFound):
		return "Choose a pending review step of this version and a decision of APPROVED or REJECTED."
	}
	return shared.UserSafeMessage(err)
}

// ============================================================================
// Access control entries
// ============================================================================

func (h *Handler) listACL(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	entries, err := h.service.Entries(r.Context(), doc.CompanyID, doc.ID)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	data := map[string]any{"Document": doc, "Entries": entries, "Controlled": h.service.Controlled(), "Rights": documents.Rights, "Effects": []string{"ALLOW", "DENY"}}
	viewer, err := h.viewer(r)
	if err == nil && viewer.Admin {
		data["Admin"] = true
		data["Principals"], err = h.service.Principals(r.Context(), doc.CompanyID)
	}
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	h.render(w, r, "pages/documents/acl.html", "Akses dokumen / Document access", data)
}

func (h *Handler) createACL(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	documentID := parseInt64(chi.URLParam(r, "id"))
	aclPath := "/documents/library/" + strconv.FormatInt(documentID, 10) + "/acl"

	expiresAt, err := parseACLExpiry(r.PostFormValue("expires_at"))
	if err != nil {
		h.redirectWithFlash(w, r, aclPath, "danger", "Expiry must be a date and time (RFC 3339 or YYYY-MM-DDTHH:MM).")
		return
	}
	principalType, principal := r.PostFormValue("principal_type"), r.PostFormValue("principal_id")
	if named, id, ok := strings.Cut(r.PostFormValue("principal"), ":"); ok { // the choice on the page
		principalType, principal = named, id
	}
	principalID := parseInt64(principal)
	req := documents.CreateACLRequest{
		CompanyID:     currentCompany(r),
		DocumentID:    &documentID,
		PrincipalType: principalType,
		PrincipalID:   &principalID,
		Permission:    r.PostFormValue("permission"),
		Effect:        r.PostFormValue("effect"),
		GrantedBy:     currentUser(r),
		ExpiresAt:     expiresAt,
	}
	if _, err := h.service.AddACL(r.Context(), req); err != nil {
		h.logger.Warn("create acl", slog.Int64("document_id", documentID), slog.Any("error", err))
		msg := shared.UserSafeMessage(err)
		switch {
		case errors.Is(err, documents.ErrACLExists):
			msg = "This principal already has that permission on the document."
		case errors.Is(err, documents.ErrInvalidACL):
			msg = "Principal type (USER or ROLE), principal id, permission and effect (ALLOW or DENY) are required."
		}
		h.redirectWithFlash(w, r, aclPath, "danger", msg)
		return
	}
	h.redirectWithFlash(w, r, aclPath, "success", "Access entry added")
}

// parseACLExpiry accepts an empty value (no expiry), RFC 3339, or the
// datetime-local form value YYYY-MM-DDTHH:MM (interpreted as UTC).
func parseACLExpiry(raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return &t, nil
	}
	t, err := time.Parse("2006-01-02T15:04", raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// clientIP returns the request's client address as the router leaves it:
// chi's RealIP middleware may already have replaced RemoteAddr with a bare
// IP, otherwise it is host:port.
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ============================================================================
// Categories
// ============================================================================

func (h *Handler) listCategories(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	categories, err := h.service.ListCategories(r.Context(), companyID)
	if err != nil {
		h.logger.Error("list categories", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/documents/categories.html", "Document Categories", map[string]any{
		"Categories": categories,
	})
}

func (h *Handler) newCategoryForm(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	categories, _ := h.service.ListCategories(r.Context(), companyID)
	h.render(w, r, "pages/documents/category_new.html", "New Category", map[string]any{
		"Categories": categories, // for parent selection
	})
}

// ============================================================================
// Signatures & Retention
// ============================================================================

// signatureChallengeTTL is how long an issued signature challenge stays
// usable.
const signatureChallengeTTL = 5 * time.Minute

func (h *Handler) createChallenge(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	versionsPath := "/documents/library/" + chi.URLParam(r, "id") + "/versions"
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.redirectWithFlash(w, r, versionsPath, "danger", "Document version not found.")
		return
	}

	challenge, err := h.service.CreateSignatureChallenge(r.Context(), currentCompany(r), version.ID, currentUser(r), r.PostFormValue("meaning"), signatureChallengeTTL)
	if err != nil {
		h.logger.Warn("create signature challenge", slog.Int64("version_id", version.ID), slog.Any("error", err))
		h.redirectWithFlash(w, r, versionsPath, "danger", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, versionsPath, "success", "Signature challenge "+challenge.ChallengeID+" issued for \""+challenge.Meaning+"\"; it expires in 5 minutes and can be used once.")
}

func (h *Handler) signVersion(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	docID := chi.URLParam(r, "id")
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "danger", "Document version not found.")
		return
	}
	versionID := version.ID
	actorID := currentUser(r)
	companyID := currentCompany(r)

	req := documents.SignDocumentRequest{
		CompanyID:         companyID,
		DocumentVersionID: versionID,
		ChallengeID:       r.PostFormValue("challenge_id"),
		SignerID:          actorID,
		Meaning:           r.PostFormValue("meaning"),
		IPAddress:         r.RemoteAddr,
		UserAgent:         r.UserAgent(),
	}

	_, err := h.service.SignProven(r.Context(), req, r.PostFormValue("credential"))
	if err != nil {
		h.logger.Warn("sign version", slog.Int64("version_id", versionID), slog.Any("error", err))
		msg := shared.UserSafeMessage(err)
		switch {
		case errors.Is(err, documents.ErrChallengeUnavailable):
			msg = "The signature challenge is unknown, expired, already used or not yours for this version. Request a new one."
		case errors.Is(err, documents.ErrSignatureMeaningRequired):
			msg = "State the meaning of your signature."
		}
		h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "danger", msg)
		return
	}

	h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "success", "Document signed successfully")
}

func (h *Handler) applyRetention(w http.ResponseWriter, r *http.Request) {
	docID := chi.URLParam(r, "id")
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "danger", "Document version not found.")
		return
	}

	err := h.service.ApplyRetention(r.Context(), version.CompanyID, version.ID)
	if err != nil {
		h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "danger", shared.UserSafeMessage(err))
		return
	}

	h.redirectWithFlash(w, r, "/documents/library/"+docID+"/versions", "success", "Retention policy applied")
}

func (h *Handler) createCategory(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)

	req := documents.CreateCategoryRequest{
		CompanyID:   companyID,
		Code:        strings.TrimSpace(r.PostFormValue("code")),
		Name:        strings.TrimSpace(r.PostFormValue("name")),
		Description: strings.TrimSpace(r.PostFormValue("description")),
		Active:      true,
		ActorID:     actorID,
	}
	if parentID := parseInt64(r.PostFormValue("parent_id")); parentID > 0 {
		req.ParentID = &parentID
	}

	_, err := h.service.CreateCategory(r.Context(), req)
	if err != nil {
		h.logger.Warn("create category", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/documents/categories/new", "danger", shared.UserSafeMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/documents/categories", "success", "Category created")
}

// ============================================================================
// Classifications
// ============================================================================

func (h *Handler) listClassifications(w http.ResponseWriter, r *http.Request) {
	classifications, err := h.service.ListClassifications(r.Context(), currentCompany(r))
	if err != nil {
		h.logger.Error("list classifications", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/documents/classifications.html", "Document Classifications", map[string]any{
		"Megabytes":       h.service.UploadMegabytes,
		"Classifications": classifications,
	})
}

// ============================================================================
// Helpers
// ============================================================================

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tpl, title string, data any) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       title,
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.Render(w, tpl, viewData); err != nil && h.logger != nil {
		h.logger.Error("render documents template", slog.Any("error", err))
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func currentUser(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func currentCompany(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	return id
}

func parseInt64(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// ============================================================================
// Advanced Documents (OCR, Collaboration, Search)
// ============================================================================

// wantsPage tells a browser from a program.
func wantsPage(r *http.Request) bool { return strings.Contains(r.Header.Get("Accept"), "text/html") }

// processOCR has the text of a version read.
func (h *Handler) processOCR(w http.ResponseWriter, r *http.Request) {
	doc := opened(r)
	jobID, err := h.service.InitiateOCRJob(r.Context(), doc.CompanyID, parseInt64(chi.URLParam(r, "versionID")), currentUser(r))
	if wantsPage(r) {
		h.outcome(w, r, libraryPath(doc.ID)+"/versions", "Berkas ini akan dibaca / The file will be read", err)
		return
	}
	switch {
	case errors.Is(err, documents.ErrNoEngine):
		shared.JSONErrorFrom(w, http.StatusServiceUnavailable, err)
	case documents.IsTextProblem(err):
		shared.JSONErrorFrom(w, http.StatusConflict, err)
	case err != nil:
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
	default:
		shared.JSONResponse(w, http.StatusAccepted, map[string]any{"job_id": jobID, "status": "PENDING"})
	}
}

// readText shows the text of a version, some pages at a time.
func (h *Handler) readText(w http.ResponseWriter, r *http.Request) {
	doc, query := opened(r), r.URL.Query()
	version, ok := h.versionOfDocument(r)
	if !ok {
		h.refuse(w, r, documents.ErrDocumentVersionNotFound)
		return
	}
	readings, err := h.service.Readings(r.Context(), doc.CompanyID, doc.ID)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	from, search := int32(min(max(parseInt64(query.Get("page")), 1), 1_000_000)), strings.TrimSpace(query.Get("q")) // #nosec G115 -- bounded
	text := func(search string) ([]documents.PageOfText, error) {
		return h.service.TextOf(r.Context(), doc.CompanyID, version.ID, currentUser(r), from, search, clientIP(r), r.UserAgent())
	}
	pages, err := text(search)
	refused, err := refusedSearch(err)
	if refused != "" { // the text all the same, with nothing marked
		pages, err = text("")
	}
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	data := map[string]any{"Document": doc, "Version": version, "Reading": readings[version.ID], "Pages": pages, "Search": search, "Refused": refused}
	link := func(page int32) string {
		return "?" + url.Values{"q": {search}, "page": {strconv.Itoa(int(page))}}.Encode()
	}
	if from > 1 {
		data["First"] = link(1)
	}
	if len(pages) == documents.TextPages {
		data["Next"] = link(pages[len(pages)-1].Number + 1)
	}
	h.render(w, r, "pages/documents/text.html", "Teks dokumen / Text of a document", data)
}

func (h *Handler) createCollaborationSession(w http.ResponseWriter, r *http.Request) {
	var in documents.CollaborationSession
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	in.HostUserID = currentUser(r)
	if version, err := h.service.GetVersion(r.Context(), in.CompanyID, in.VersionID); err != nil || version.DocumentID != opened(r).ID {
		shared.JSONErrorFrom(w, http.StatusNotFound, documents.ErrDocumentVersionNotFound)
		return
	}
	created, err := h.service.CreateCollaborationSession(r.Context(), in)
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) recordCollaborationChange(w http.ResponseWriter, r *http.Request) {
	var in documents.CollaborationChange
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	in.ActorID = currentUser(r)
	in.SessionID = parseInt64(chi.URLParam(r, "sessionID"))
	if of, err := h.service.SessionDocument(r.Context(), in.CompanyID, in.SessionID); err != nil || of != opened(r).ID {
		shared.JSONErrorFrom(w, http.StatusNotFound, documents.ErrDocumentNotFound)
		return
	}
	created, err := h.service.RecordCollaborationChange(r.Context(), in)
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

// refusedSearch is what to tell somebody whose search was not carried out, or the error if it is another one.
func refusedSearch(err error) (string, error) {
	if errors.Is(err, documents.ErrSearchTooLong) || errors.Is(err, documents.ErrSearchTooHeavy) {
		return shared.UserSafeMessage(err), nil
	}
	return "", err
}

// searchContent is the library for people, and a list of documents for programs.
func (h *Handler) searchContent(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if wantsPage(r) || query == "" && !strings.Contains(r.Header.Get("Accept"), "application/json") {
		h.listDocuments(w, r)
		return
	}
	if query == "" {
		shared.JSONResponse(w, http.StatusOK, []documents.Document{})
		return
	}
	viewer, err := h.viewer(r)
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	results, err := h.service.List(r.Context(), documents.ListFilter{Viewer: viewer, CompanyID: viewer.CompanyID, Search: query, Limit: 20})
	refused, err := refusedSearch(err)
	if refused != "" {
		shared.JSONError(w, http.StatusBadRequest, refused)
		return
	}
	if err != nil {
		shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
		return
	}
	shared.JSONResponse(w, http.StatusOK, results)
}
