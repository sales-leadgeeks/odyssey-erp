package users

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const testPassword = "correct-horse-battery"

type fakeUserService struct {
	err   error
	calls []CreateUserInput
}

func (f *fakeUserService) CreateUser(_ context.Context, in CreateUserInput) (User, error) {
	f.calls = append(f.calls, in)
	if f.err != nil {
		return User{}, f.err
	}
	return User{ID: 50, Email: in.Email, Name: in.Name}, nil
}

// fakeRBAC is both the middleware permission reader and the role catalog.
type fakeRBAC struct {
	perms     []string
	roles     []rbac.Role
	rolePerms map[int64][]string
}

func (f *fakeRBAC) EffectivePermissions(context.Context, int64) ([]string, error) {
	return f.perms, nil
}

func (f *fakeRBAC) ListRoles(context.Context) ([]rbac.Role, error) { return f.roles, nil }

func (f *fakeRBAC) ListRolePermissions(_ context.Context, roleID int64) ([]rbac.Permission, error) {
	out := make([]rbac.Permission, 0, len(f.rolePerms[roleID]))
	for _, name := range f.rolePerms[roleID] {
		out = append(out, rbac.Permission{Name: name})
	}
	return out, nil
}

// People and Rights make it the directory as well.
func (f *fakeRBAC) People(context.Context, access.Actor) ([]access.Entry, error) { return nil, nil }

func (f *fakeRBAC) Rights(context.Context, access.Actor) ([]string, error) { return f.perms, nil }

func newFakeRBAC(perms ...string) *fakeRBAC {
	return &fakeRBAC{
		perms: perms,
		roles: []rbac.Role{{ID: 1, Name: "Clerk"}, {ID: 2, Name: "Superadmin"}},
		rolePerms: map[int64][]string{
			1: {shared.PermUsersView},
			2: {shared.PermUsersView, "finance.gl.edit"},
		},
	}
}

func newTestHandler(t *testing.T, svc userService, rb *fakeRBAC, globalRoles ...string) *Handler {
	t.Helper()
	templates, err := view.NewEngine()
	require.NoError(t, err)
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, templates, shared.NewCSRFManager("secret"), nil, rbac.Middleware{Service: rb}, globalRoles...)
	h.service = svc
	h.SetDirectory(rb)
	return h
}

func sessionRequest(t *testing.T, method, target string, form url.Values, user, company string) *http.Request {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	sess, err := sessions.Load(context.Background(), req)
	require.NoError(t, err)
	if user != "" {
		sess.SetUser(user)
	}
	if company != "" {
		sess.Set("company_id", company)
	}
	return req.WithContext(shared.ContextWithSession(req.Context(), sess))
}

func validForm() url.Values {
	return url.Values{
		"name":             {"Ada Lovelace"},
		"email":            {"ada@example.com"},
		"password":         {testPassword},
		"password_confirm": {testPassword},
		"role_id":          {"1"},
	}
}

func TestCreateUserHandler(t *testing.T) {
	mismatch := validForm()
	mismatch.Set("password_confirm", "something-else-entirely")

	tests := []struct {
		name        string
		form        url.Values
		user        string
		company     string
		svcErr      error
		wantStatus  int
		wantCalls   int
		wantBody    []string
		wantNotBody []string
	}{
		{name: "success redirects", form: validForm(), user: "7", company: "3", wantStatus: http.StatusSeeOther, wantCalls: 1},
		{
			name: "validation error re-renders with fields and no password", form: validForm(), user: "7", company: "3",
			svcErr:     &ValidationError{Fields: map[string]string{"email": "Enter a valid email address."}},
			wantStatus: http.StatusUnprocessableEntity, wantCalls: 1,
			wantBody:    []string{`value="Ada Lovelace"`, `value="ada@example.com"`, `<option value="1" selected>`, "Enter a valid email address."},
			wantNotBody: []string{testPassword},
		},
		{
			name: "role not assignable is 422", form: validForm(), user: "7", company: "3", svcErr: ErrRoleNotAssignable,
			wantStatus: http.StatusUnprocessableEntity, wantCalls: 1, wantNotBody: []string{testPassword},
		},
		{
			name: "role not found is 422", form: validForm(), user: "7", company: "3", svcErr: ErrRoleNotFound,
			wantStatus: http.StatusUnprocessableEntity, wantCalls: 1,
		},
		{
			name: "password confirmation mismatch is 422 without service call", form: mismatch, user: "7", company: "3",
			wantStatus: http.StatusUnprocessableEntity, wantBody: []string{"Passwords do not match.", `value="Ada Lovelace"`},
			wantNotBody: []string{testPassword, "something-else-entirely"},
		},
		{
			name: "duplicate email is 409", form: validForm(), user: "7", company: "3", svcErr: ErrEmailTaken,
			wantStatus: http.StatusConflict, wantCalls: 1,
			wantBody: []string{"A user with this email already exists.", `value="ada@example.com"`}, wantNotBody: []string{testPassword},
		},
		{name: "unexpected error is 500", form: validForm(), user: "7", company: "3", svcErr: errors.New("boom"), wantStatus: http.StatusInternalServerError, wantCalls: 1},
		{name: "no company is 403", form: validForm(), user: "7", wantStatus: http.StatusForbidden},
		{name: "no user is 401", form: validForm(), company: "3", wantStatus: http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeUserService{err: tc.svcErr}
			h := newTestHandler(t, svc, newFakeRBAC(shared.PermUsersView, shared.PermUsersEdit))
			rec := httptest.NewRecorder()
			h.createUser(rec, sessionRequest(t, http.MethodPost, "/users", tc.form, tc.user, tc.company))

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			require.Len(t, svc.calls, tc.wantCalls)
			body := rec.Body.String()
			for _, s := range tc.wantBody {
				require.Contains(t, body, s)
			}
			for _, s := range tc.wantNotBody {
				require.NotContains(t, body, s)
			}
			if tc.wantStatus == http.StatusSeeOther {
				require.Equal(t, "/users", rec.Header().Get("Location"))
				in := svc.calls[0]
				require.Equal(t, int64(7), in.ActorID)
				require.Equal(t, int64(3), in.CompanyID)
				require.Equal(t, int64(1), in.RoleID)
				require.Equal(t, testPassword, in.Password)
				require.ElementsMatch(t, []string{shared.PermUsersView, shared.PermUsersEdit}, in.ActorPermissions)
			}
		})
	}
}

func TestCreateUserFormOffersOnlyAssignableRoles(t *testing.T) {
	h := newTestHandler(t, &fakeUserService{}, newFakeRBAC(shared.PermUsersView, shared.PermUsersEdit))
	rec := httptest.NewRecorder()
	h.showCreateUserForm(rec, sessionRequest(t, http.MethodGet, "/users/new", nil, "7", "3"))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Contains(t, body, `<option value="1"`)
	require.Contains(t, body, "Clerk")
	require.NotContains(t, body, "Superadmin", "a role granting permissions the actor lacks must not be offered")
	require.Contains(t, body, `name="csrf_token"`)
	require.Equal(t, 2, strings.Count(body, `autocomplete="new-password"`))
}

func TestCreateUserRouteRequiresUsersEdit(t *testing.T) {
	tests := []struct {
		name       string
		perms      []string
		wantStatus int
		wantCalls  int
	}{
		{name: "view only is forbidden", perms: []string{shared.PermUsersView}, wantStatus: http.StatusForbidden},
		{name: "users.edit is allowed", perms: []string{shared.PermUsersView, shared.PermUsersEdit}, wantStatus: http.StatusSeeOther, wantCalls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeUserService{}
			h := newTestHandler(t, svc, newFakeRBAC(tc.perms...))
			router := chi.NewRouter()
			router.Route("/users", h.MountRoutes)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, sessionRequest(t, http.MethodPost, "/users/", validForm(), "7", "3"))
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			require.Len(t, svc.calls, tc.wantCalls)

			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, sessionRequest(t, http.MethodGet, "/users/new", nil, "7", "3"))
			if tc.wantCalls == 0 {
				require.Equal(t, http.StatusForbidden, rec.Code)
			} else {
				require.Equal(t, http.StatusOK, rec.Code)
			}
		})
	}
}

func TestCreateUserFormOmitsGlobalRoles(t *testing.T) {
	tests := []struct {
		name   string
		global []string
		want   bool
	}{
		{"zero-permission global role hidden", []string{" clerk "}, false},
		{"case-insensitive", []string{"CLERK"}, false},
		{"unrelated global role keeps clerk", []string{"superadmin"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rb := newFakeRBAC(shared.PermUsersView, shared.PermUsersEdit)
			rb.rolePerms[1] = nil // zero-permission role
			h := newTestHandler(t, &fakeUserService{}, rb, tc.global...)
			rec := httptest.NewRecorder()
			h.showCreateUserForm(rec, sessionRequest(t, http.MethodGet, "/users/new", nil, "7", "3"))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, strings.Contains(rec.Body.String(), `<option value="1"`))
		})
	}
}
