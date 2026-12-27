package app

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"
)

// TestTheAccessLogKeepsNoSecretWord: a provider that checks an address sends one in the query, which the handler still gets.
func TestTheAccessLogKeepsNoSecretWord(t *testing.T) {
	var written bytes.Buffer
	before := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(&written, "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = before })
	word := ""
	handler := accessLog(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { word = r.URL.Query().Get("hub.verify_token") }))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/webhooks/connectors/1/2?hub.mode=subscribe&hub.verify_token=secretword", nil))
	require.Equal(t, "secretword", word)
	require.Contains(t, written.String(), "/webhooks/connectors/1/2")
	require.NotContains(t, written.String(), "secretword")
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/sales/orders?q=7", nil))
	require.Contains(t, written.String(), "/sales/orders?q=7")
}
