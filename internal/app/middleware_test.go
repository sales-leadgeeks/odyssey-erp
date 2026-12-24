package app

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
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func applyMiddleware(h http.Handler, middlewares []func(http.Handler) http.Handler) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		h = middlewares[i](h)
	}
	return h
}

func TestCSRFMiddlewareRejectsMissingTokenAndAllowsValidToken(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	sessionManager := shared.NewSessionManager(client, "session", "secret", time.Hour, false)
	csrfManager := shared.NewCSRFManager("csrfsecret")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := applyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), MiddlewareStack(MiddlewareConfig{Logger: logger, SessionManager: sessionManager, CSRFManager: csrfManager}))

	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/settings/security/password", strings.NewReader("current_password=old&new_password=newpass123&confirm_password=newpass123")))
	require.Equal(t, http.StatusForbidden, missing.Code)

	primeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	sess, err := sessionManager.Load(context.Background(), primeReq)
	require.NoError(t, err)
	token, err := csrfManager.EnsureToken(context.Background(), sess)
	require.NoError(t, err)
	primeRes := httptest.NewRecorder()
	require.NoError(t, sessionManager.Commit(context.Background(), primeRes, primeReq, sess))

	allowedReq := httptest.NewRequest(http.MethodPost, "/settings/security/password", strings.NewReader("current_password=old&new_password=newpass123&confirm_password=newpass123"))
	allowedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	allowedReq.Header.Set("X-CSRF-Token", token)
	allowedReq.AddCookie(&http.Cookie{Name: sessionManager.CookieName(), Value: sess.ID})
	allowed := httptest.NewRecorder()
	handler.ServeHTTP(allowed, allowedReq)
	require.Equal(t, http.StatusOK, allowed.Code)
}

func TestBankFeedWebhookSkipsBrowserSessionAndCSRF(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := applyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}), MiddlewareStack(MiddlewareConfig{Logger: logger}))

	req := httptest.NewRequest(http.MethodPost, "/finance/bankfeeds/webhooks/stripe", strings.NewReader(`{"type":"account.updated"}`))
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)

	require.Equal(t, http.StatusAccepted, res.Code)
}

// TestAFormThatIsTooLargeSaysSo, also when its size was not announced and the token
// that would let it in was cut off.
func TestAFormThatIsTooLargeSaysSo(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	handler := applyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), MiddlewareStack(MiddlewareConfig{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Config: &Config{MaxUploadMB: 1},
		SessionManager: shared.NewSessionManager(client, "session", "secret", time.Hour, false), CSRFManager: shared.NewCSRFManager("csrfsecret"),
	}))
	body := "--x\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\n" + strings.Repeat("a", 2<<20) + "\r\n--x--\r\n"
	for _, announced := range []bool{true, false} {
		req := httptest.NewRequest(http.MethodPost, "/documents/library/1/versions", strings.NewReader(body))
		if !announced {
			req.ContentLength = -1
		}
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, res.Code, "announced: %v", announced)
	}
}
