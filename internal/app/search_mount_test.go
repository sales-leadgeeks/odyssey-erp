package app_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/search"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type stubSearchService struct {
	calls  int
	scope  search.Scope
	query  string
	result []search.SearchResult
}

func (s *stubSearchService) Search(_ context.Context, scope search.Scope, query string, _ int) ([]search.SearchResult, error) {
	s.calls++
	s.scope = scope
	s.query = query
	return s.result, nil
}

// searchRouter builds a router with the search handler mounted and returns a
// cookie factory for sessions with the given user and company values ("" means
// unset).
func searchRouter(t *testing.T, svc *stubSearchService, permissions []string) (http.Handler, func(user, company string) *http.Cookie) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	engine, err := view.NewEngine()
	require.NoError(t, err)
	sessions := shared.NewSessionManager(client, "session", "secret", time.Hour, false)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rbacMW := rbac.Middleware{Service: deliveryPermReader{permissions: permissions}}

	router := app.NewRouter(app.RouterParams{
		Logger:         logger,
		Templates:      engine,
		SessionManager: sessions,
		CSRFManager:    shared.NewCSRFManager("csrfsecret"),
		RBACMiddleware: rbacMW,
		SearchHandler:  search.NewHandler(logger, svc, rbacMW),
	})

	cookie := func(user, company string) *http.Cookie {
		seedReq := httptest.NewRequest(http.MethodGet, "/", nil)
		sess, err := sessions.Load(context.Background(), seedReq)
		require.NoError(t, err)
		if user != "" {
			sess.SetUser(user)
		}
		if company != "" {
			sess.Set("company_id", company)
		}
		rec := httptest.NewRecorder()
		require.NoError(t, sessions.Commit(context.Background(), rec, seedReq, sess))
		cookies := rec.Result().Cookies()
		require.NotEmpty(t, cookies)
		return cookies[0]
	}
	return router, cookie
}

func TestSearchRouteRequiresSessionAndCompany(t *testing.T) {
	svc := &stubSearchService{}
	router, cookie := searchRouter(t, svc, []string{shared.PermCustomerView})

	cases := []struct {
		name    string
		user    string
		company string
		want    int
	}{
		{name: "no session", want: http.StatusUnauthorized},
		{name: "session without company", user: "42", want: http.StatusForbidden},
		{name: "session with zero company", user: "42", company: "0", want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/search?q=ab", nil)
			if tc.user != "" || tc.company != "" {
				req.AddCookie(cookie(tc.user, tc.company))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code)
		})
	}
	assert.Zero(t, svc.calls, "the search service must not run without a session and company")
}

func TestSearchRouteReachesHandlerWithSessionAndCompany(t *testing.T) {
	svc := &stubSearchService{result: []search.SearchResult{{
		Type: search.TypeCustomer, ID: 1, Title: "Acme", URL: "/sales/customers/1",
	}}}
	router, cookie := searchRouter(t, svc, []string{shared.PermCustomerView})

	req := httptest.NewRequest(http.MethodGet, "/api/search?q=ab", nil)
	req.AddCookie(cookie("42", "7"))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var got []search.SearchResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, svc.result, got)

	require.Equal(t, 1, svc.calls)
	assert.Equal(t, "ab", svc.query)
	assert.Equal(t, int64(7), svc.scope.CompanyID)
	assert.Equal(t, map[string]bool{search.TypeCustomer: true}, svc.scope.Types)
}
