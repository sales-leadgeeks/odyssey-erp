package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// The workspace company scope reads rbac_user_role_assignments through the
// sqlc queries in sql/queries/rbac.sql. These tests pin which statements run
// for each case and with which arguments.

const (
	sqlListUserCompanies         = `-- name: ListUserCompanies :many`
	sqlUserHasActiveAssignment   = `-- name: UserHasActiveCompanyAssignment :one`
	sqlUserGlobalRoleNames       = `-- name: UserGlobalRoleNames :many`
	sqlAllCompaniesOrderedByName = `SELECT id, name FROM companies ORDER BY name, id`
)

func newWorkspaceMock(t *testing.T) pgxmock.PgxPoolIface {
	t.Helper()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	t.Cleanup(mock.Close)
	return mock
}

func TestLoadWorkspaceCompaniesReadsActiveAssignments(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(int64(3), "Alpha").AddRow(int64(9), "Beta"))

	companies, err := loadWorkspaceCompanies(context.Background(), mock, 7, nil)
	require.NoError(t, err)
	require.Equal(t, []workspaceCompany{{ID: 3, Name: "Alpha"}, {ID: 9, Name: "Beta"}}, companies)
	require.NoError(t, mock.ExpectationsWereMet(), "no global-role lookup when RBAC_GLOBAL_ROLES is empty")
}

func TestLoadWorkspaceCompaniesEmptyWithoutAssignments(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}))

	companies, err := loadWorkspaceCompanies(context.Background(), mock, 7, nil)
	require.NoError(t, err)
	require.NotNil(t, companies, "an empty list must encode as [] in /api/me")
	require.Empty(t, companies)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestLoadWorkspaceCompaniesGlobalRoleSeesEveryCompany(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserGlobalRoleNames).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"name"}).AddRow("viewer").AddRow("Group Operator"))
	mock.ExpectQuery(sqlAllCompaniesOrderedByName).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(int64(1), "Alpha").AddRow(int64(2), "Beta"))

	companies, err := loadWorkspaceCompanies(context.Background(), mock, 7, []string{" group operator "})
	require.NoError(t, err)
	require.Equal(t, []workspaceCompany{{ID: 1, Name: "Alpha"}, {ID: 2, Name: "Beta"}}, companies)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestLoadWorkspaceCompaniesUnlistedRoleIsScoped(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserGlobalRoleNames).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"name"}).AddRow("admin"))
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(int64(3), "Alpha"))

	companies, err := loadWorkspaceCompanies(context.Background(), mock, 7, []string{"group-operator"})
	require.NoError(t, err)
	require.Equal(t, []workspaceCompany{{ID: 3, Name: "Alpha"}}, companies)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResolveWorkspaceCompanyKeepsPermittedCompany(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserHasActiveAssignment).
		WithArgs(int64(7), int64(3)).
		WillReturnRows(pgxmock.NewRows([]string{"has_assignment"}).AddRow(true))

	got, err := resolveWorkspaceCompany(context.Background(), mock, 7, 3, nil)
	require.NoError(t, err)
	require.Equal(t, int64(3), got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResolveWorkspaceCompanyReplacesForeignCompany(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserHasActiveAssignment).
		WithArgs(int64(7), int64(4)).
		WillReturnRows(pgxmock.NewRows([]string{"has_assignment"}).AddRow(false))
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(int64(9), "Alpha").AddRow(int64(3), "Beta"))

	got, err := resolveWorkspaceCompany(context.Background(), mock, 7, 4, nil)
	require.NoError(t, err)
	require.Equal(t, int64(9), got, "first permitted company by name, then id")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResolveWorkspaceCompanyUnsetPicksFirstPermitted(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(int64(9), "Alpha"))

	got, err := resolveWorkspaceCompany(context.Background(), mock, 7, 0, nil)
	require.NoError(t, err)
	require.Equal(t, int64(9), got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResolveWorkspaceCompanyFailsClosedWithoutAssignments(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlListUserCompanies).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}))

	got, err := resolveWorkspaceCompany(context.Background(), mock, 7, 0, nil)
	require.NoError(t, err)
	require.Zero(t, got, "no implicit lowest-id company")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRequireActiveCompany(t *testing.T) {
	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	cases := []struct {
		name    string
		user    string
		company string
		want    int
	}{
		{"signed in without company", "7", "", http.StatusForbidden},
		{"signed in with company 0", "7", "0", http.StatusForbidden},
		{"signed in with company", "7", "3", http.StatusNoContent},
		{"anonymous passes to the route's own checks", "", "", http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/finance/ar/invoices", nil)
			sess, err := sessions.Load(context.Background(), req)
			require.NoError(t, err)
			if tc.user != "" {
				sess.SetUser(tc.user)
			}
			if tc.company != "" {
				sess.Set("company_id", tc.company)
			}
			rec := httptest.NewRecorder()
			requireActiveCompany(ok).ServeHTTP(rec, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
			require.Equal(t, tc.want, rec.Code)
		})
	}
}

// TestActiveCompanyScopeLookupErrorFailsClosed: when the assignment lookup
// fails, the request is refused with 500, the handler does not run and the
// session company is left untouched. Clearing it would make the next request
// fall back to the first permitted company by name: a silent company switch.
func TestActiveCompanyScopeLookupErrorFailsClosed(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserHasActiveAssignment).
		WithArgs(int64(7), int64(3)).
		WillReturnError(errors.New("connection reset"))

	sessions := shared.NewSessionManager(nil, "s", "secret", time.Hour, false)
	req := httptest.NewRequest(http.MethodGet, "/finance/ar/invoices", nil)
	sess, err := sessions.Load(context.Background(), req)
	require.NoError(t, err)
	sess.SetUser("7")
	sess.Set("company_id", "3")

	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	})
	rec := httptest.NewRecorder()
	activeCompanyScope(mock, nil, nil)(next).ServeHTTP(rec, req.WithContext(shared.ContextWithSession(req.Context(), sess)))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.False(t, reached, "the route must not run on a lookup error")
	require.Equal(t, "3", sess.Get("company_id"), "a lookup error must not change the session company")
	require.NoError(t, mock.ExpectationsWereMet())
}

const sqlBranchPermitted = `FROM branches b`

func TestWorkspaceBranchPermittedUsesAssignmentsOnly(t *testing.T) {
	// The legacy user_roles table must never grant a branch: a user with
	// permissions but no assignment gets no company, and so no branch.
	require.NotContains(t, workspaceBranchPermittedSQL, "user_roles")
	require.NotContains(t, workspaceBranchPermittedSQL, "role_permissions")

	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlBranchPermitted).
		WithArgs(int64(5), int64(3), int64(7), false).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(false))

	ok, err := workspaceBranchPermitted(context.Background(), mock, 7, 3, 5, nil)
	require.NoError(t, err)
	require.False(t, ok, "no active assignment means no branch")
	require.NoError(t, mock.ExpectationsWereMet(), "no global-role lookup when RBAC_GLOBAL_ROLES is empty")
}

func TestWorkspaceBranchPermittedAllowsAssignedBranch(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlBranchPermitted).
		WithArgs(int64(5), int64(3), int64(7), false).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))

	ok, err := workspaceBranchPermitted(context.Background(), mock, 7, 3, 5, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWorkspaceBranchPermittedGlobalRoleSkipsAssignmentRequirement(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlUserGlobalRoleNames).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"name"}).AddRow("Group Operator"))
	mock.ExpectQuery(sqlBranchPermitted).
		WithArgs(int64(5), int64(3), int64(7), true).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))

	ok, err := workspaceBranchPermitted(context.Background(), mock, 7, 3, 5, []string{" group operator "})
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWorkspaceBranchPermittedLookupErrorFailsClosed(t *testing.T) {
	mock := newWorkspaceMock(t)
	mock.ExpectQuery(sqlBranchPermitted).
		WithArgs(int64(5), int64(3), int64(7), false).
		WillReturnError(errors.New("connection reset"))

	ok, err := workspaceBranchPermitted(context.Background(), mock, 7, 3, 5, nil)
	require.Error(t, err)
	require.False(t, ok)
}

// /pos is mounted behind companyScoped: a signed-in user without an active
// company gets 403 before any POS handler runs. The POS handler here has no
// database pool, so reaching it would answer 503 instead.
func TestPOSRouteRequiresActiveCompany(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	engine, err := view.NewEngine()
	require.NoError(t, err)
	sessions := shared.NewSessionManager(client, "session", "secret", time.Hour, false)
	middleware := rbac.Middleware{Service: forecastRoutePermissionReader{permissions: []string{"pos.view"}}}
	router := NewRouter(RouterParams{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Templates:      engine,
		SessionManager: sessions,
		CSRFManager:    shared.NewCSRFManager("csrfsecret"),
		RBACMiddleware: middleware,
		POSHandler:     pos.NewHandler(pos.NewService(nil), middleware),
	})

	cases := []struct {
		name    string
		company string
		want    int
	}{
		{"no company", "", http.StatusForbidden},
		{"company 0", "0", http.StatusForbidden},
		// Company set: the request passes companyScoped and reaches the POS
		// handler, which has no pool and answers 503.
		{"company set", "3", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedReq := httptest.NewRequest(http.MethodGet, "/", nil)
			sess, err := sessions.Load(context.Background(), seedReq)
			require.NoError(t, err)
			sess.SetUser("7")
			if tc.company != "" {
				sess.Set("company_id", tc.company)
			}
			seedRec := httptest.NewRecorder()
			require.NoError(t, sessions.Commit(context.Background(), seedRec, seedReq, sess))
			cookies := seedRec.Result().Cookies()
			require.NotEmpty(t, cookies)

			req := httptest.NewRequest(http.MethodGet, "/pos/catalog", nil)
			req.AddCookie(cookies[0])
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			require.Equal(t, tc.want == http.StatusServiceUnavailable, strings.Contains(rec.Body.String(), "POS database unavailable"))
		})
	}
}
