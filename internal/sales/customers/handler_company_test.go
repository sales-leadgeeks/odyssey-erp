package customers

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// sessionRequest builds a request carrying a session with the given user and
// company (empty = not set), as internal/delivery/orders/handler_company_test.go
// does.
func sessionRequest(t *testing.T, method, target string, body io.Reader, user, company string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	if method == http.MethodPost {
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

// customerRouter mounts every customer action without RBAC (the handler, not
// the permission middleware, is under test).
var testTemplates = sync.OnceValues(func() (*view.Engine, error) { return view.NewEngine() })

func customerRouter(t *testing.T, repo *memoryRepo) http.Handler {
	t.Helper()
	templates, err := testTemplates()
	require.NoError(t, err)
	h := NewHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), NewService(repo), templates, shared.NewCSRFManager("secret"), rbac.Middleware{})
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/customers", h.List)
	r.Get("/customers/{id}", h.Show)
	r.Get("/customers/new", h.ShowForm)
	r.Post("/customers", h.Create)
	r.Get("/customers/{id}/edit", h.ShowEditForm)
	r.Post("/customers/{id}/edit", h.Update)
	r.Post("/customers/{id}/deactivate", h.Deactivate)
	r.Post("/customers/{id}/reactivate", h.Reactivate)
	return r
}

// TestCustomerHandlersRequireSessionIdentity: without a session user and
// active company every customer action answers 401 and touches nothing;
// there is no fallback company or user.
func TestCustomerHandlersRequireSessionIdentity(t *testing.T) {
	form := url.Values{"code": {"C9"}, "name": {"Nine"}, "country": {"ID"}}.Encode()
	routes := []struct{ method, target string }{
		{http.MethodGet, "/customers"},
		{http.MethodGet, "/customers/1"},
		{http.MethodGet, "/customers/new"},
		{http.MethodPost, "/customers"},
		{http.MethodGet, "/customers/1/edit"},
		{http.MethodPost, "/customers/1/edit"},
		{http.MethodPost, "/customers/1/deactivate"},
		{http.MethodPost, "/customers/1/reactivate"},
	}
	identities := map[string][2]string{"no session values": {"", ""}, "no company": {"7", ""}, "no user": {"", "1"}, "company 0": {"7", "0"}}
	for _, rt := range routes {
		for name, id := range identities {
			repo := newMemoryRepo()
			repo.customers[1] = &Customer{ID: 1, CompanyID: 1, Code: "C1", Name: "One"}
			repo.nextID = 2
			rec := httptest.NewRecorder()
			customerRouter(t, repo).ServeHTTP(rec, sessionRequest(t, rt.method, rt.target, strings.NewReader(form), id[0], id[1]))
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s with %s", rt.method, rt.target, name)
			require.Len(t, repo.customers, 1, "%s %s with %s created a customer", rt.method, rt.target, name)
			require.Zero(t, repo.updates, "%s %s with %s updated a customer", rt.method, rt.target, name)
		}
	}
	rec := httptest.NewRecorder()
	customerRouter(t, newMemoryRepo()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/customers", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "request without any session")
}

// TestCustomerShowUsesSessionCompany: company 2's customer is not found for a
// company 1 session.
func TestCustomerShowUsesSessionCompany(t *testing.T) {
	repo := newMemoryRepo()
	repo.customers[1] = &Customer{ID: 1, CompanyID: 2, Code: "C2", Name: "Two"}
	rec := httptest.NewRecorder()
	customerRouter(t, repo).ServeHTTP(rec, sessionRequest(t, http.MethodGet, "/customers/1", nil, "7", "1"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, []int64{1}, repo.companies)
}
