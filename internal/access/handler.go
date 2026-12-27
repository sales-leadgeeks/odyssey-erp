package access

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler serves the pages.
type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	given     func(ctx context.Context, userID int64)
}

// OnNewPassword is called after somebody got a new password from whoever manages accounts.
func (h *Handler) OnNewPassword(tell func(ctx context.Context, userID int64)) { h.given = tell }

// NewHandler returns a handler.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, middleware rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, rbac: middleware}
}

// MountRoutes registers the pages. They need the scope that says in which companies
// the user may work.
func (h *Handler) MountRoutes(r chi.Router) {
	allow := func(permissions ...string) chi.Router { return r.With(h.rbac.RequireAny(permissions...)) }
	allow(shared.PermUsersView, shared.PermUsersEdit, shared.PermPermissionsAssign).Get("/users", h.people)
	allow(shared.PermUsersView, shared.PermUsersEdit, shared.PermPermissionsAssign).Get("/users/{id}", h.person)
	allow(shared.PermUsersEdit).Post("/users/{id}", h.account)
	allow(shared.PermPermissionsAssign).Post("/users/{id}/roles", h.giveRole)
	allow(shared.PermPermissionsAssign).Post("/assignments/{id}/end", h.endRole)
	allow(shared.PermPermissionsReview).Get("/reviews", h.reviews)
	allow(shared.PermPermissionsReview).Get("/reviews/export", h.exportReviews)
	allow(shared.PermPermissionsReview).Post("/reviews", h.openReview)
	allow(shared.PermPermissionsReview).Post("/reviews/{id}", h.decideReview)
	allow(shared.PermRolesView, shared.PermRolesEdit, shared.PermPermissionsAssign).Get("/roles/{id}", h.role)
	allow(shared.PermPermissionsAssign).Post("/roles/{id}", h.setRole)
	allow(shared.PermPermissionsReview, shared.PermPermissionsAssign).Get("/duties", h.duties)
	allow(shared.PermPermissionsReview).Post("/duties", h.decideDuty)
	allow(shared.PermRolesView, shared.PermRolesEdit, shared.PermPermissionsAssign).Get("/compare", h.compare)
	allow(shared.PermRolesView, shared.PermRolesEdit, shared.PermPermissionsAssign).Get("/templates", h.suggestions)
	r.With(h.rbac.RequireAll(shared.PermRolesEdit, shared.PermPermissionsAssign)).Post("/templates/{key}", h.roleFrom)
}

// ActorOf returns who asks, from the scope of the request.
func ActorOf(r *http.Request) Actor {
	scope := mdshared.ScopeFrom(r.Context())
	return Actor{UserID: scope.UserID, CompanyID: scope.CompanyID, Companies: scope.Companies, Organization: scope.Shared}
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

// Status is the answer to a refusal.
func Status(err error) int {
	switch {
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrOwn), errors.Is(err, ErrGlobalRole), errors.Is(err, ErrNoLonger), errors.Is(err, ErrMoreRights), errors.Is(err, ErrOtherCompany), errors.Is(err, ErrEveryCompany):
		return http.StatusForbidden
	case errors.Is(err, ErrAlready), errors.Is(err, ErrEmailTaken), errors.Is(err, ErrReviewClosed), errors.Is(err, ErrReviewName), errors.Is(err, ErrBusy), errors.Is(err, ErrChanged), errors.Is(err, shared.ErrChangedMeanwhile), errors.Is(err, ErrLastOfItsKind), errors.Is(err, ErrWayIn), errors.Is(err, ErrRoleName), errors.Is(err, ErrReviewMoved), errors.Is(err, ErrDuties):
		return http.StatusConflict
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrRole), errors.Is(err, ErrBranch):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// JSON serves the older JSON addresses under /permissions with the same rules.
type JSON struct {
	Service *Service
	Read    *rbac.Service
}

// AssignRole implements rbac.Administration.
func (j JSON) AssignRole(r *http.Request, in rbac.ScopedRoleAssignmentInput) (rbac.ScopedRoleAssignment, error) {
	var from *time.Time
	if !in.ValidFrom.IsZero() {
		from = &in.ValidFrom
	}
	id, err := j.Service.GiveRole(r.Context(), ActorOf(r), in.UserID, NewRole{RoleID: in.RoleID, BranchID: in.BranchID, From: from, Until: in.ValidTo, Reason: in.Reason})
	if err != nil {
		return rbac.ScopedRoleAssignment{}, err
	}
	held, err := j.Read.ListRoleAssignmentsInCompany(r.Context(), in.CompanyID, in.UserID)
	if err != nil {
		return rbac.ScopedRoleAssignment{}, err
	}
	for _, a := range held {
		if a.ID == id {
			return a, nil
		}
	}
	return rbac.ScopedRoleAssignment{}, ErrNotFound
}

// RemoveAssignment implements rbac.Administration.
func (j JSON) RemoveAssignment(r *http.Request, assignmentID int64) error {
	return j.Service.EndRole(r.Context(), ActorOf(r), assignmentID)
}

// OpenReview implements rbac.Administration.
func (j JSON) OpenReview(r *http.Request, in rbac.OpenAccessReviewInput) (rbac.AccessReview, error) {
	id, err := j.Service.OpenReview(r.Context(), ActorOf(r), in.SubjectUserID, in.ReviewKey)
	if err != nil {
		return rbac.AccessReview{}, err
	}
	return j.Read.GetAccessReview(r.Context(), in.CompanyID, id)
}

// DecideReview implements rbac.Administration.
func (j JSON) DecideReview(r *http.Request, reviewID int64, decision rbac.AccessReviewDecision) (rbac.AccessReview, error) {
	decision = rbac.AccessReviewDecision(strings.ToUpper(strings.TrimSpace(string(decision))))
	if decision != rbac.AccessReviewApprove && decision != rbac.AccessReviewRevoke {
		return rbac.AccessReview{}, ErrInvalid
	}
	actor := ActorOf(r)
	if err := j.Service.DecideReview(r.Context(), actor, reviewID, decision == rbac.AccessReviewApprove, ""); err != nil {
		return rbac.AccessReview{}, err
	}
	return j.Read.GetAccessReview(r.Context(), actor.CompanyID, reviewID)
}

// Status implements rbac.Administration.
func (JSON) Status(err error) int {
	if status := Status(err); status != http.StatusInternalServerError {
		return status
	}
	return 0
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data["May"] = map[string]bool{}
	for _, permission := range granted {
		data["May"].(map[string]bool)[strings.ReplaceAll(permission, ".", "_")] = true
	}
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.Render(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}); err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	status := Status(err)
	if status == http.StatusInternalServerError {
		h.logger.ErrorContext(r.Context(), "access administration", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, status, "")
		return
	}
	shared.WriteHTTPError(w, status, Words(err))
}

// Words is what somebody reads about a refusal.
func Words(err error) string {
	var duties *DutiesError
	if errors.As(err, &duties) {
		return duties.Message()
	}
	return shared.UserSafeMessage(err)
}

// done goes back to a page with the outcome.
func (h *Handler) done(w http.ResponseWriter, r *http.Request, path, success string, err error) {
	message := shared.FlashMessage{Kind: "success", Message: success}
	if err != nil {
		if Status(err) == http.StatusInternalServerError || errors.Is(err, ErrNotFound) {
			h.fail(w, r, err)
			return
		}
		message = shared.FlashMessage{Kind: "error", Message: Words(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func personPath(id int64) string { return "/access/users/" + strconv.FormatInt(id, 10) }

func (h *Handler) people(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/users", http.StatusSeeOther) // the list has one address
}

func (h *Handler) person(w http.ResponseWriter, r *http.Request) {
	h.personPage(w, r, "")
}

func (h *Handler) personPage(w http.ResponseWriter, r *http.Request, password string) {
	person, err := h.service.Person(r.Context(), ActorOf(r), pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if password != "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	h.render(w, r, "pages/access/person.html", person.Email, map[string]any{"Person": person, "Refused": reason(person.Refusal), "NotGiven": reason(person.GiveRefusal), "Password": password, "ReviewKey": time.Now().Format("2006-01")})
}

// reason is a refusal in words, or nothing.
func reason(refusal error) string {
	if refusal == nil {
		return ""
	}
	return Words(refusal)
}

// account changes what is the same in every company: name, email, password, and
// whether the account is open.
func (h *Handler) account(w http.ResponseWriter, r *http.Request) {
	ctx, actor, id := r.Context(), ActorOf(r), pathID(r)
	switch r.PostFormValue("action") {
	case "rename":
		err := shared.StillAsSeen(ctx)
		if err == nil {
			err = h.service.Rename(ctx, actor, id, r.PostFormValue("name"), r.PostFormValue("email"))
		}
		h.done(w, r, personPath(id), "Data disimpan / Saved", err)
	case "close":
		h.done(w, r, personPath(id), "Akun ditutup dan sesinya berakhir / The account is closed and its sessions have ended", h.service.SetActive(ctx, actor, id, false))
	case "reopen":
		h.done(w, r, personPath(id), "Akun dibuka lagi / The account is open again", h.service.SetActive(ctx, actor, id, true))
	case "password":
		password, err := h.service.ResetPassword(ctx, actor, id)
		if err != nil {
			h.done(w, r, personPath(id), "", err)
			return
		}
		if h.given != nil {
			h.given(ctx, id)
		}
		h.personPage(w, r, password) // shown once, and in no session or log
	default:
		h.done(w, r, personPath(id), "", ErrInvalid)
	}
}

func (h *Handler) giveRole(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	if r.PostFormValue("branch_id") != "" { // a page of the release before
		h.done(w, r, personPath(id), "", ErrBranch)
		return
	}
	var in NewRole
	in.RoleID, _ = strconv.ParseInt(r.PostFormValue("role_id"), 10, 64)
	if text := r.PostFormValue("until"); text != "" {
		day, err := time.ParseInLocation("2006-01-02", text, time.Local)
		if err != nil {
			h.done(w, r, personPath(id), "", ErrInvalid)
			return
		}
		end := day.AddDate(0, 0, 1) // the last day counts
		in.Until = &end
	}
	in.Reason = r.PostFormValue("reason")
	_, err := h.service.GiveRole(r.Context(), ActorOf(r), id, in)
	h.done(w, r, personPath(id), "Peran diberikan / Role given", err)
}

func (h *Handler) endRole(w http.ResponseWriter, r *http.Request) {
	person, _ := strconv.ParseInt(r.PostFormValue("person"), 10, 64)
	h.done(w, r, personPath(person), "Peran diakhiri / Role ended", h.service.EndRole(r.Context(), ActorOf(r), pathID(r)))
}

func (h *Handler) reviews(w http.ResponseWriter, r *http.Request) {
	actor := ActorOf(r)
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	all, err := h.service.Reviews(r.Context(), actor, name, 1000)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	people, err := h.service.People(r.Context(), Actor{UserID: actor.UserID, CompanyID: actor.CompanyID})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var open, decided []Review
	for _, review := range all {
		if review.Open {
			open = append(open, review)
		} else {
			decided = append(decided, review)
		}
	}
	h.render(w, r, "pages/access/reviews.html", "Tinjauan akses / Access reviews", map[string]any{"Reviews": open, "Decided": decided, "Name": name, "People": people, "Me": actor.UserID, "ReviewKey": time.Now().Format("2006-01")})
}

// exportReviews gives an auditor what was asked, held and decided.
func (h *Handler) exportReviews(w http.ResponseWriter, r *http.Request) {
	all, err := h.service.Reviews(r.Context(), ActorOf(r), r.URL.Query().Get("name"), 0)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="access-reviews.csv"`)
	yes := map[bool]string{true: "yes", false: "no"}
	day := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format("2006-01-02 15:04:05 -07:00")
	}
	out := csv.NewWriter(w)
	rows := [][]string{{"review", "email", "name", "account_open", "second_step", "last_sign_in", "roles", "conflicts_of_duties", "status", "decision", "opened_by", "opened_at", "decided_by", "decided_at"}}
	for _, v := range all {
		status, decision := "decided", "ended"
		switch {
		case v.Open:
			status, decision = "open", ""
		case v.Kept:
			decision = "kept"
		}
		rows = append(rows, []string{v.Key, v.Person, v.Name, yes[v.Active], yes[v.SecondStep], day(v.LastSignIn), v.Roles, v.Combined, status, decision, v.OpenedBy, day(&v.OpenedAt), v.DecidedBy, day(v.DecidedAt)})
	}
	for _, row := range rows {
		if err := shared.WriteCSVRow(out, row...); err != nil {
			h.logger.ErrorContext(r.Context(), "export access reviews", slog.Any("error", err))
			return
		}
	}
	out.Flush()
}

func (h *Handler) openReview(w http.ResponseWriter, r *http.Request) {
	if r.PostFormValue("person") == "all" {
		n, err := h.service.OpenReviews(r.Context(), ActorOf(r), r.PostFormValue("review_key"))
		h.done(w, r, "/access/reviews", fmt.Sprintf("%d tinjauan dibuka / %d reviews opened", n, n), err)
		return
	}
	person, _ := strconv.ParseInt(r.PostFormValue("person"), 10, 64)
	_, err := h.service.OpenReview(r.Context(), ActorOf(r), person, r.PostFormValue("review_key"))
	h.done(w, r, "/access/reviews", "Tinjauan dibuka / Review opened", err)
}

func (h *Handler) decideReview(w http.ResponseWriter, r *http.Request) {
	decision := r.PostFormValue("decision")
	if decision != "keep" && decision != "end" {
		h.done(w, r, "/access/reviews", "", ErrInvalid)
		return
	}
	seen := r.PostFormValue("seen")
	if seen == "" {
		h.done(w, r, "/access/reviews", "", ErrReviewMoved)
		return
	}
	h.done(w, r, "/access/reviews", "Keputusan disimpan / Decision saved", h.service.DecideReview(r.Context(), ActorOf(r), pathID(r), decision == "keep", seen))
}

type permissionGroup struct {
	Name        string
	Permissions []RolePermission
}

func (h *Handler) role(w http.ResponseWriter, r *http.Request) {
	actor := ActorOf(r)
	page, err := h.service.Role(r.Context(), actor, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var groups []permissionGroup
	var granted []string
	for _, p := range page.Permissions {
		area, _, _ := strings.Cut(p.Name, ".")
		if len(groups) == 0 || groups[len(groups)-1].Name != area {
			groups = append(groups, permissionGroup{Name: area})
		}
		last := &groups[len(groups)-1]
		last.Permissions = append(last.Permissions, p)
		if p.Granted {
			granted = append(granted, p.Name)
		}
	}
	h.render(w, r, "pages/access/role.html", page.Name, map[string]any{"ID": pathID(r), "Name": page.Name, "Groups": groups, "Conflicts": combined(granted), "Refused": reason(page.Refusal)})
}

func (h *Handler) setRole(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.done(w, r, "/roles", "", ErrInvalid)
		return
	}
	ids := func(form url.Values, name string) (list []int64) {
		for _, text := range form[name] {
			if id, err := strconv.ParseInt(text, 10, 64); err == nil {
				list = append(list, id)
			}
		}
		return list
	}
	id := pathID(r)
	err := h.service.SetRole(r.Context(), ActorOf(r), id, ids(r.PostForm, "opened"), ids(r.PostForm, "granted"))
	h.done(w, r, "/access/roles/"+strconv.FormatInt(id, 10), "Hak peran disimpan / Permissions of the role saved", err)
}

func (h *Handler) duties(w http.ResponseWriter, r *http.Request) {
	page, err := h.service.Duties(r.Context(), ActorOf(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/access/duties.html", "Pemisahan tugas / Separation of duties", map[string]any{"Page": page, "Watched": Conflicts})
}

func (h *Handler) decideDuty(w http.ResponseWriter, r *http.Request) {
	person, _ := strconv.ParseInt(r.PostFormValue("person"), 10, 64)
	conflicts := r.PostForm["conflict"]
	switch r.PostFormValue("decision") {
	case "accept":
		h.done(w, r, "/access/duties", "Alasan disimpan / Reason saved", h.service.Accept(r.Context(), ActorOf(r), person, conflicts, r.PostFormValue("reason")))
	case "reopen":
		h.done(w, r, "/access/duties", "Alasan dicabut / Reason taken back", h.service.Refuse(r.Context(), ActorOf(r), person, strings.Join(conflicts, "")))
	default:
		h.done(w, r, "/access/duties", "", ErrInvalid)
	}
}

func (h *Handler) compare(w http.ResponseWriter, r *http.Request) {
	page, err := h.service.Compare(r.Context(), r.URL.Query().Get("one"), r.URL.Query().Get("other"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/access/compare.html", "Bandingkan peran / Compare roles", map[string]any{"Page": page})
}

func (h *Handler) suggestions(w http.ResponseWriter, r *http.Request) {
	templates, err := h.service.Suggestions(r.Context(), ActorOf(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, "pages/access/templates.html", "Contoh peran / Role templates", map[string]any{"Templates": templates, "Everywhere": ActorOf(r).Organization})
}

func (h *Handler) roleFrom(w http.ResponseWriter, r *http.Request) {
	id, err := h.service.RoleFrom(r.Context(), ActorOf(r), chi.URLParam(r, "key"), r.PostFormValue("name"))
	page := "/access/templates"
	if err == nil {
		page = "/access/roles/" + strconv.FormatInt(id, 10)
	}
	h.done(w, r, page, "Peran dibuat; belum dipegang siapa pun / Role created; nobody holds it yet", err)
}
