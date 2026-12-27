package documentshttp

import (
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httprate"

	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// commenters write comments, on every document that they may read. The routes ask for the same.
var commenters = []string{shared.PermDocumentsVersion, shared.PermDocumentsReview, shared.PermDocumentsApprove, shared.PermDocumentsAdmin}

// An open page asks again every few seconds whether something is new (features/live). Each question is a request like
// any other: it ends with the session, the permission or the access entry, and between two of them the server keeps
// nothing for the page.
func (h *Handler) following() chi.Middlewares {
	const perMinute = 60 // of one person: five pages at their fastest
	atOnce := h.service.QuestionsAtOnce()
	return chi.Middlewares{
		httprate.Limit(perMinute, time.Minute, httprate.WithKeyFuncs(func(r *http.Request) (string, error) { return strconv.FormatInt(currentUser(r), 10), nil })),
		middleware.ThrottleBacklog(atOnce, 4*atOnce, time.Second), // a few wait for a moment, the others ask again later
	}
}

func reviewPath(version documents.DocumentVersion) string {
	return "/documents/control/" + strconv.FormatInt(version.DocumentID, 10) + "/versions/" + strconv.FormatInt(version.ID, 10) + "/review"
}

// livePart is a part of the page that changes while it is open. The mark tells one state from another.
type livePart struct {
	Name string        `json:"name"`
	Mark string        `json:"mark"`
	HTML template.HTML `json:"html"`
}

// asking is the part with the form that asks for a review. It has typed fields and only ever goes away.
const asking = "ask"

// liveParts are the parts of the page of a version as the viewer sees them now.
func (h *Handler) liveParts(r *http.Request) ([]livePart, documents.Review, error) {
	found, ctx := access(r), r.Context()
	review, err := h.service.ReviewOf(ctx, found.viewer, found.version)
	if err != nil {
		return nil, review, err
	}
	open, settled, err := h.service.CommentsOn(ctx, found.CompanyID, found.version.ID)
	if err != nil {
		return nil, review, err
	}
	people, err := h.service.Join(ctx, found.viewer, found.ID)
	if err != nil { // the page is as good without it
		h.logger.WarnContext(ctx, "audience of a document", slog.Any("error", err))
	}
	active := found.Status != documents.StatusArchived
	if review.Mine != 0 { // they were chosen, or anybody may; it takes the right all the same
		may := active && holds(found.granted, shared.PermDocumentsReview, shared.PermDocumentsApprove)
		if may {
			if may, err = h.service.May(ctx, found.viewer, found.ID, documents.RightApprove); err != nil {
				return nil, review, err
			}
		}
		if !may {
			review.Mine = 0
		}
	}
	data := map[string]any{
		"Document": found.Document, "Version": found.version, "Review": review, "Open": open, "Settled": settled, "People": people, "Texts": h.service.ShowsTexts(),
		"Path": strings.TrimSuffix(reviewPath(found.version), "/review"), "CSRF": shared.CSRFTokenFromContext(ctx), "Active": active,
		"MayComment": active && holds(found.granted, commenters...),
	}
	parts := make([]livePart, 0, 5)
	for _, name := range []string{"people", "review", "decide", "comments"} {
		part := livePart{Name: name}
		if part.HTML, err = h.templates.Part("pages/documents/review.html", "partials/documents/live_"+name+".html", data); err != nil {
			return nil, review, err
		}
		sum := sha256.Sum256([]byte(part.HTML))
		part.Mark = hex.EncodeToString(sum[:6])
		parts = append(parts, part)
	}
	ask := livePart{Name: asking}
	if active && review.Newest && found.version.Status == documents.StatusDraft {
		ask.Mark = "open"
	}
	return append(parts, ask), review, nil
}

// live returns the parts that are not as the page has them. The page names what it has as "name:mark" with spaces.
func (h *Handler) live(w http.ResponseWriter, r *http.Request) {
	parts, _, err := h.liveParts(r)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	has := map[string]bool{}
	for _, mark := range strings.Fields(r.Header.Get("X-Live-Marks")) {
		has[mark] = true
	}
	changed := []livePart{}
	for _, part := range parts {
		if !has[part.Name+":"+part.Mark] {
			changed = append(changed, part)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	if len(changed) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	shared.JSONResponse(w, http.StatusOK, map[string]any{"parts": changed})
}

// reviewPage shows the review of a version and the comments on it.
func (h *Handler) reviewPage(w http.ResponseWriter, r *http.Request) {
	found, query := access(r), r.URL.Query()
	parts, review, err := h.liveParts(r)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	data := map[string]any{"Document": found.Document, "Version": found.version, "Review": review, "Path": strings.TrimSuffix(reviewPath(found.version), "/review"), "Page": max(parseInt64(query.Get("page")), 0), "Texts": h.service.ShowsTexts()}
	parted := map[string]livePart{}
	for _, part := range parts {
		parted[part.Name] = part
	}
	may, err := h.actions(r, found.Document)
	if err != nil {
		h.refuse(w, r, err)
		return
	}
	data["Parts"], data["May"] = parted, may
	data["MayComment"] = found.Status != documents.StatusArchived && holds(found.granted, commenters...)
	data["Asks"] = parted[asking].Mark != "" && may["Submit"]
	step := parseInt64(query.Get("pass"))
	for _, s := range review.Steps {
		if s.ID == step && s.MayPassOn {
			data["Passing"] = s
		}
	}
	if data["Asks"] == true || data["Passing"] != nil {
		if data["People"], err = h.service.Reviewers(r.Context(), found.CompanyID, found.version.ID); err != nil {
			h.refuse(w, r, err)
			return
		}
	}
	if id := parseInt64(query.Get("answer")); id > 0 {
		open, _, err := h.service.CommentsOn(r.Context(), found.CompanyID, found.version.ID)
		if err != nil {
			h.refuse(w, r, err)
			return
		}
		for _, comment := range open {
			if comment.ID == id {
				data["Answering"] = comment
			}
		}
	}
	h.render(w, r, "pages/documents/review.html", "Tinjauan dan komentar / Review and comments", data)
}

func (h *Handler) askForReview(w http.ResponseWriter, r *http.Request, version documents.DocumentVersion) {
	plan := documents.ReviewPlan{InTurn: r.PostFormValue("order") == "turn"}
	for _, text := range r.PostForm["reviewer"] {
		if text != "" { // a line that was left empty
			plan.Reviewers = append(plan.Reviewers, parseInt64(text))
		}
	}
	var err error
	if text := strings.TrimSpace(r.PostFormValue("needed")); text != "" {
		if plan.Needed, err = strconv.Atoi(text); err != nil || plan.Needed < 1 {
			err = documents.ErrReviewPlan
		}
	}
	if err == nil {
		plan.Due, err = shared.DayOr(r.PostFormValue("due_on"), time.Time{})
	}
	if err == nil {
		err = h.service.AskForReview(r.Context(), version.CompanyID, version.ID, currentUser(r), plan)
	}
	h.outcome(w, r, reviewPath(version), "Versi ini diajukan untuk ditinjau / The version was submitted for review", err)
}

func (h *Handler) passOn(w http.ResponseWriter, r *http.Request) {
	found := access(r)
	err := h.service.PassOn(r.Context(), found.viewer, found.version.ID, parseInt64(r.PostFormValue("step_id")), parseInt64(r.PostFormValue("reviewer")), r.PostFormValue("reason"))
	h.outcome(w, r, reviewPath(found.version), "Tinjauan dioper / The review was passed on", err)
}

func (h *Handler) comment(w http.ResponseWriter, r *http.Request) {
	found, in := access(r), documents.NewComment{Place: r.PostFormValue("place"), Body: r.PostFormValue("body"), Answers: parseInt64(r.PostFormValue("comment_id"))}
	var err error
	if text := strings.TrimSpace(r.PostFormValue("page")); text != "" {
		if in.Page, err = strconv.Atoi(text); err != nil || in.Page < 1 {
			err = documents.ErrPlace
		}
	}
	if err == nil {
		err = h.service.Comment(shared.OnceOnly(r, "documents.comment"), found.CompanyID, found.version.ID, found.viewer.UserID, in)
	}
	h.outcome(w, r, reviewPath(found.version)+"#comments", "Komentar ditambahkan / Comment added", err)
}

func (h *Handler) settle(w http.ResponseWriter, r *http.Request) {
	found, settled := access(r), r.PostFormValue("settled") != "0"
	message := "Komentar selesai / The comment is settled"
	if !settled {
		message = "Komentar dibuka lagi / The comment is open again"
	}
	version, err := h.service.Settle(r.Context(), found.CompanyID, found.ID, parseInt64(chi.URLParam(r, "commentID")), found.viewer.UserID, settled)
	path := libraryPath(found.ID) + "/versions"
	if version != 0 {
		path = reviewPath(documents.DocumentVersion{ID: version, DocumentID: found.ID}) + "#comments"
	}
	h.outcome(w, r, path, message, err)
}
