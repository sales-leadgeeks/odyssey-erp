package app

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClientAddressBelievesOnlyOurProxies(t *testing.T) {
	trusted, err := parseTrustedProxies([]string{"10.0.0.0/8", " 127.0.0.1 ", "::1/128", "198.51.100.0/24"})
	require.NoError(t, err)
	_, err = parseTrustedProxies([]string{"everybody"})
	require.Error(t, err)
	for _, tc := range []struct{ name, peer, forwarded, realIP, want string }{
		{"direct", "203.0.113.7:4000", "", "", "203.0.113.7:4000"},
		{"a visitor who claims to be another", "203.0.113.7:4000", "9.9.9.9", "9.9.9.9", "203.0.113.7:4000"},
		{"one proxy", "127.0.0.1:4000", "203.0.113.7", "203.0.113.7", "203.0.113.7"},
		{"what the visitor sent stands first", "10.0.0.2:4000", "9.9.9.9, 203.0.113.7", "", "203.0.113.7"},
		{"a proxy that passes X-Real-IP on", "10.0.0.2:4000", "203.0.113.7", "9.9.9.9", "203.0.113.7"},
		{"behind a load balancer", "10.0.0.2:4000", "9.9.9.9, 203.0.113.7, 198.51.100.4", "", "203.0.113.7"},
		{"somebody in the office", "10.0.0.2:4000", "10.1.2.3", "", "10.1.2.3"},
		{"rubbish", "10.0.0.2:4000", "9.9.9.9, <script>", "", "10.0.0.2"},
		{"only X-Real-IP", "10.0.0.2:4000", "", "203.0.113.7", "203.0.113.7"},
		{"IPv6", "[::1]:4000", "2001:db8::7", "", "2001:db8::7"},
		{"IPv4 in IPv6", "[::ffff:10.0.0.2]:4000", "203.0.113.7", "", "203.0.113.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			h := clientAddress(trusted, slog.New(slog.DiscardHandler))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.RemoteAddr }))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.peer
			r.Header.Set("True-Client-IP", "9.9.9.9")
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if tc.realIP != "" {
				r.Header.Set("X-Real-IP", tc.realIP)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			require.Equal(t, tc.want, got)
		})
	}
}
