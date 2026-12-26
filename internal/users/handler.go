package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// userService is the part of *Service the handler uses.
type userService interface {
	CreateUser(ctx context.Context, in CreateUserInput) (User, error)
}

// RoleCatalog lists roles and their permissions for the create form.
// *rbac.Service satisfies it.
type RoleCatalog interface {
	ListRoles(ctx context.Context) ([]rbac.Role, error)
	ListRolePermissions(ctx context.Context, roleID int64) ([]rbac.Permission, error)
}

// Directory lists the people an administrator may see. *access.Service is one.
type Directory interface {
	People(ctx context.Context, actor access.Actor) ([]access.Entry, error)
	// Rights lists the permissions the actor can pass on.
	Rights(ctx context.Context, actor access.Actor) ([]string, error)
}

// Handler manages user management endpoints.
type Handler struct {
	people    Directory
	logger    *slog.Logger
	service   userService
	roles     RoleCatalog
	global    roleNameSet
	templates *view.Engine
	csrf      *shared.CSRFManager
	sessions  *shared.SessionManager
	rbac      rbac.Middleware
}

// NewHandler builds Handler instance. The role catalog for the create form
// is taken from the RBAC middleware's service when it implements RoleCatalog
// (the production *rbac.Service does). globalRoles are the RBAC_GLOBAL_ROLES
// names; those roles are left out of the form.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, sessions *shared.SessionManager, rbac rbac.Middleware, globalRoles ...string) *Handler {
	roles, _ := rbac.Service.(RoleCatalog)
	return &Handler{logger: logger, service: service, roles: roles, global: newRoleNameSet(globalRoles), templates: templates, csrf: csrf, sessions: sessions, rbac: rbac}
}

func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermUsersView))
		r.Get("/", h.listUsers)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermUsersEdit))
		r.Get("/new", h.showCreateUserForm)
		r.Post("/", h.createUser)
	})
}

type formErrors map[string]string

// createUserForm holds the values echoed back into the form. It has no
// password field on purpose: passwords are never re-rendered.
type createUserForm struct {
	Name   string
	Email  string
	RoleID int64
	Reason string
}

type roleOption struct {
	ID   int64
	Name string
}

// SetDirectory connects the list of people and the rules about roles.
func (h *Handler) SetDirectory(people Directory) { h.people = people }

func (h *Handler) listUsers(w http.ResponseWriter, r *http.Request) {
	if h.people == nil {
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, "")
		return
	}
	people, err := h.people.People(r.Context(), access.ActorOf(r))
	if err != nil {
		h.logger.Error("list users failed", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("list users failed", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.render(w, r, "pages/access/people.html", map[string]any{"People": people, "MayAdd": slices.Contains(granted, shared.PermUsersEdit), "MayReview": slices.Contains(granted, shared.PermPermissionsReview)}, http.StatusOK)
}

// actor resolves the acting user and active company from the session and
// the actor's granted permissions. On failure it writes the response and
// returns ok=false.
func (h *Handler) actor(w http.ResponseWriter, r *http.Request) (userID, companyID int64, perms []string, ok bool) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return 0, 0, nil, false
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(sess.User()), 10, 64)
	if err != nil || userID <= 0 {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return 0, 0, nil, false
	}
	identity, hasCompany := shared.IdentityFromContext(r.Context())
	if !hasCompany {
		shared.WriteHTTPError(w, http.StatusForbidden, "An active company is required to create users.")
		return 0, 0, nil, false
	}
	if h.people == nil {
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, "")
		return 0, 0, nil, false
	}
	asked := access.ActorOf(r)
	asked.UserID, asked.CompanyID = identity.UserID, identity.CompanyID
	if perms, err = h.people.Rights(r.Context(), asked); err != nil {
		h.logger.Error("users: resolve actor permissions", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return 0, 0, nil, false
	}
	return identity.UserID, identity.CompanyID, perms, true
}

// assignableRoles returns the non-global roles whose every permission the actor holds.
func (h *Handler) assignableRoles(ctx context.Context, actorPerms []string) ([]roleOption, error) {
	if h.roles == nil {
		return nil, errors.New("role catalog not configured")
	}
	roles, err := h.roles.ListRoles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	options := make([]roleOption, 0, len(roles))
	for _, role := range roles {
		if h.global.has(role.Name) {
			continue
		}
		perms, err := h.roles.ListRolePermissions(ctx, role.ID)
		if err != nil {
			return nil, fmt.Errorf("list permissions of role %d: %w", role.ID, err)
		}
		names := make([]string, len(perms))
		for i, p := range perms {
			names[i] = p.Name
		}
		if CanAssignRole(actorPerms, names) {
			options = append(options, roleOption{ID: role.ID, Name: role.Name})
		}
	}
	return options, nil
}

func (h *Handler) showCreateUserForm(w http.ResponseWriter, r *http.Request) {
	_, _, perms, ok := h.actor(w, r)
	if !ok {
		return
	}
	h.renderForm(w, r, perms, createUserForm{}, formErrors{}, http.StatusOK)
}

// renderForm renders the create form with the actor's assignable roles.
func (h *Handler) renderForm(w http.ResponseWriter, r *http.Request, actorPerms []string, form createUserForm, errs formErrors, status int) {
	roles, err := h.assignableRoles(r.Context(), actorPerms)
	if err != nil {
		h.logger.Error("users: load assignable roles", slog.Any("error", err))
		errs["general"] = "Roles could not be loaded. Try again later."
		status = http.StatusInternalServerError
	}
	h.render(w, r, "pages/users/form.html", map[string]any{
		"Form":   form,
		"Roles":  roles,
		"Errors": errs,
	}, status)
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request) {
	actorID, companyID, perms, ok := h.actor(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		h.renderForm(w, r, perms, createUserForm{}, formErrors{"general": "The form could not be read."}, http.StatusBadRequest)
		return
	}

	form := createUserForm{
		Name:   strings.TrimSpace(r.PostFormValue("name")),
		Email:  strings.TrimSpace(r.PostFormValue("email")),
		Reason: strings.TrimSpace(r.PostFormValue("reason")),
	}
	errs := formErrors{}
	if raw := strings.TrimSpace(r.PostFormValue("role_id")); raw != "" {
		roleID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || roleID <= 0 {
			errs["role_id"] = "Choose a role."
		} else {
			form.RoleID = roleID
		}
	}
	password := r.PostFormValue("password")
	if password != r.PostFormValue("password_confirm") {
		errs["password_confirm"] = "Passwords do not match."
	}
	if len(errs) > 0 {
		h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		return
	}

	created, err := h.service.CreateUser(r.Context(), CreateUserInput{
		Name:             form.Name,
		Email:            form.Email,
		Password:         password,
		RoleID:           form.RoleID,
		CompanyID:        companyID,
		ActorID:          actorID,
		ActorPermissions: perms,
		Reason:           form.Reason,
	})
	if err != nil {
		var verr *ValidationError
		switch {
		case errors.As(err, &verr):
			for field, msg := range verr.Fields {
				switch field {
				case "company_id", "actor_id":
					errs["general"] = msg
				default:
					errs[field] = msg
				}
			}
			h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		case errors.Is(err, ErrRoleNotAssignable):
			errs["role_id"] = "You cannot assign a role that grants permissions you do not hold."
			h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		case errors.Is(err, ErrRoleNotFound):
			errs["role_id"] = "The selected role no longer exists."
			h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		case errors.Is(err, ErrEmailTaken):
			errs["email"] = "A user with this email already exists."
			h.renderForm(w, r, perms, form, errs, http.StatusConflict)
		case errors.Is(err, access.ErrDuties):
			errs["reason"] = access.Words(err)
			h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		case errors.Is(err, access.ErrInvalid):
			errs["reason"] = "Alasan paling banyak 500 karakter / At most 500 characters"
			h.renderForm(w, r, perms, form, errs, http.StatusUnprocessableEntity)
		case errors.Is(err, access.ErrNoLonger), errors.Is(err, access.ErrBusy):
			errs["general"] = shared.UserSafeMessage(err)
			h.renderForm(w, r, perms, form, errs, access.Status(err))
		default:
			h.logger.Error("users: create user", slog.Any("error", err))
			errs["general"] = "The user could not be created. Try again later."
			h.renderForm(w, r, perms, form, errs, http.StatusInternalServerError)
		}
		return
	}

	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: fmt.Sprintf("User %s created.", created.Email)})
	}
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, template string, data map[string]any, status int) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{Title: "Pengguna / Users", CSRFToken: csrfToken, Flash: flash, CurrentPath: r.URL.Path, Data: data}
	if err := h.templates.RenderStatus(w, template, viewData, status); err != nil {
		h.logger.Error("render template", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}
