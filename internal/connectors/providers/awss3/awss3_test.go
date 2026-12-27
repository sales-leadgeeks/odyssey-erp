package awss3_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/awss3"
)

func connection(t *testing.T, change map[string]any) *connectors.Connection {
	t.Helper()
	secret := map[string]any{"access_key_id": "sandbox-key", "secret_access_key": "sandbox-secret", "region": "us-east-1", "bucket": "reports", "use_path_style": true}
	for name, value := range change {
		secret[name] = value
	}
	content, err := json.Marshal(secret)
	require.NoError(t, err)
	return &connectors.Connection{CompanyID: 1, SecretRef: string(content)}
}

// TestAFileArrivesWhole: any bytes, under its name, signed and with a checksum.
func TestAFileArrivesWhole(t *testing.T) {
	content := []byte("PK\x03\x04\x00\xff not a text")
	var got []byte
	var request *http.Request
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request = r
		got, _ = io.ReadAll(r.Body)
	}))
	defer store.Close()
	adapter := awss3.NewAdapter(slog.Default(), nil, connectors.ProviderOptions{HTTPClient: store.Client(), DevelopmentMode: true})
	conn := connection(t, map[string]any{"endpoint": store.URL})
	require.NoError(t, adapter.PutFile(context.Background(), conn, "reports/7/a b.xlsx", "application/x-test", content))
	require.Equal(t, http.MethodPut, request.Method)
	require.Equal(t, "/reports/reports/7/a b.xlsx", request.URL.Path)
	require.Equal(t, content, got)
	require.Equal(t, "application/x-test", request.Header.Get("Content-Type"))
	require.Contains(t, request.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=sandbox-key/")
	require.NotEmpty(t, request.Header.Get("X-Amz-Checksum-Sha256"))
	require.ErrorContains(t, adapter.PutFile(context.Background(), conn, " ", "", content), "needs a name")
}

// TestALargeFileHasTime: a question to the bucket is given up soon, and a file on a slow line is not. Whoever sends it says
// how long it may take.
func TestALargeFileHasTime(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		time.Sleep(200 * time.Millisecond)
	}))
	defer store.Close()
	client := store.Client()
	client.Timeout = 50 * time.Millisecond
	adapter := awss3.NewAdapter(slog.Default(), nil, connectors.ProviderOptions{HTTPClient: client, DevelopmentMode: true})
	conn := connection(t, map[string]any{"endpoint": store.URL})
	_, err := adapter.CheckHealth(t.Context(), conn)
	require.Error(t, err)
	require.NoError(t, adapter.PutFile(t.Context(), conn, "a", "b", []byte("x")))
	ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	require.ErrorIs(t, adapter.PutFile(ctx, conn, "a", "b", []byte("x")), context.DeadlineExceeded)
	require.Equal(t, 50*time.Millisecond, client.Timeout)
}

func TestARefusalIsAnError(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>InvalidAccessKeyId</Code><Message>No such key</Message></Error>`)
	}))
	defer store.Close()
	adapter := awss3.NewAdapter(slog.Default(), nil, connectors.ProviderOptions{HTTPClient: store.Client(), DevelopmentMode: true})
	require.ErrorContains(t, adapter.PutFile(context.Background(), connection(t, map[string]any{"endpoint": store.URL}), "a", "b", nil), "InvalidAccessKeyId")
}

func TestWhatASecretNeeds(t *testing.T) {
	adapter := awss3.NewAdapter(slog.Default(), nil, connectors.ProviderOptions{AllowPlaintextCredentials: true})
	require.NoError(t, adapter.ValidateConnection(context.Background(), connection(t, nil)))
	require.NoError(t, adapter.ValidateConnection(context.Background(), connection(t, map[string]any{"endpoint": "https://storage.example.test"})))
	for want, change := range map[string]map[string]any{
		"bucket is required":                       {"bucket": " "},
		"region is required":                       {"region": ""},
		"secret_access_key are required":           {"secret_access_key": ""},
		"endpoint has to be an https address":      {"endpoint": "http://storage.example.test"},
		"cannot unmarshal bool into Go struct fie": {"bucket": true},
	} {
		require.ErrorContains(t, adapter.ValidateConnection(context.Background(), connection(t, change)), want)
	}
}

func TestItAnswersNobody(t *testing.T) {
	adapter := awss3.NewAdapter(slog.Default(), nil)
	require.Error(t, adapter.VerifyCallbackSignature(context.Background(), &connectors.Connection{SecretRef: "secret"}, nil, nil))
	require.ErrorIs(t, adapter.ExecuteCommand(context.Background(), &connectors.Connection{}, &connectors.OutboxCommand{CommandType: "bi.export"}), connectors.ErrUnsupportedOperation)
}
