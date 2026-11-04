package app_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type deliveryPermReader struct{ permissions []string }

func (r deliveryPermReader) EffectivePermissions(context.Context, int64) ([]string, error) {
	return r.permissions, nil
}

func (r deliveryPermReader) EffectivePermissionsInScope(context.Context, int64, rbac.AccessScope, time.Time) ([]string, error) {
	return r.permissions, nil
}

// deliveryRouter builds a router and a session cookie for user 42 / company 7.
func deliveryRouter(t *testing.T, inv *inventory.Service, permissions []string) (http.Handler, *http.Cookie) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	engine, err := view.NewEngine()
	require.NoError(t, err)
	sessions := shared.NewSessionManager(client, "session", "secret", time.Hour, false)

	router := app.NewRouter(app.RouterParams{
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Templates:        engine,
		SessionManager:   sessions,
		CSRFManager:      shared.NewCSRFManager("csrfsecret"),
		RBACMiddleware:   rbac.Middleware{Service: deliveryPermReader{permissions: permissions}},
		InventoryService: inv,
	})

	seedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	sess, err := sessions.Load(context.Background(), seedReq)
	require.NoError(t, err)
	sess.SetUser("42")
	sess.Set("company_id", "7")
	rec := httptest.NewRecorder()
	require.NoError(t, sessions.Commit(context.Background(), rec, seedReq, sess))
	cookies := rec.Result().Cookies()
	require.NotEmpty(t, cookies)
	return router, cookies[0]
}

func TestDeliveryWithoutInventoryServiceReturns503(t *testing.T) {
	router, cookie := deliveryRouter(t, nil, []string{shared.PermDeliveryOrderView})

	req := httptest.NewRequest(http.MethodGet, "/delivery/orders", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "delivery routes not mounted: InventoryService is nil")
}

func TestDeliveryWithoutInventoryServiceKeepsAuthGate(t *testing.T) {
	router, cookie := deliveryRouter(t, nil, nil)

	// No session: the permission wrapper rejects before the 503 handler.
	anon := httptest.NewRecorder()
	router.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/delivery/orders", nil))
	assert.NotEqual(t, http.StatusServiceUnavailable, anon.Code)
	assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusSeeOther, http.StatusFound}, anon.Code)

	// Session without the permission is also rejected, not told 503.
	req := httptest.NewRequest(http.MethodGet, "/delivery/orders", nil)
	req.AddCookie(cookie)
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, req)
	assert.Equal(t, http.StatusForbidden, denied.Code)
}

func TestDeliveryMountedWithInventoryService(t *testing.T) {
	router, _ := deliveryRouter(t, &inventory.Service{}, []string{shared.PermDeliveryOrderView})

	entries, err := app.WalkRoutes(router)
	require.NoError(t, err)
	var orders, wildcard bool
	for _, e := range entries {
		if strings.HasPrefix(e.Pattern, "/delivery/orders") {
			orders = true
		}
		if e.Pattern == "/delivery/*" {
			wildcard = true
		}
	}
	assert.True(t, orders, "delivery order routes must be mounted when InventoryService is set")
	assert.False(t, wildcard, "the 503 fallback must not be mounted when InventoryService is set")
}
