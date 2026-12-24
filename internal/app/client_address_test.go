package app

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
		{"with a port", "10.0.0.2:4000", "9.9.9.9, 203.0.113.7:51234", "", "203.0.113.7"},
		{"IPv6 with a port", "10.0.0.2:4000", "[2001:db8::7]:51234", "", "2001:db8::7"},
		{"IPv4 in IPv6", "[::ffff:10.0.0.2]:4000", "203.0.113.7", "", "203.0.113.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, clientOf(trusted, tc.peer, tc.forwarded, tc.realIP))
		})
	}
}

// TestAnOfficeCannotNameAnotherAddress: without a list of proxies, whoever is in a
// private network looks like a proxy, but is counted as themselves.
func TestAnOfficeCannotNameAnotherAddress(t *testing.T) {
	for _, tc := range []struct{ name, peer, forwarded, want string }{
		{"through nginx on the same host", "127.0.0.1:4000", "198.18.0.1, 192.168.1.50", "192.168.1.50"},
		{"through a proxy in the network", "10.0.0.2:4000", "198.18.0.1, 10.1.2.3", "10.1.2.3"},
		{"from outside", "127.0.0.1:4000", "198.18.0.1, 203.0.113.7", "203.0.113.7"},
		{"not through a proxy", "203.0.113.7:4000", "198.18.0.1", "203.0.113.7:4000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, clientOf(nil, tc.peer, tc.forwarded, ""))
		})
	}
}

func clientOf(trusted []netip.Prefix, peer, forwarded, realIP string) (got string) {
	h := clientAddress(trusted, slog.New(slog.DiscardHandler))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.RemoteAddr }))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = peer
	r.Header.Set("True-Client-IP", "9.9.9.9")
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	if realIP != "" {
		r.Header.Set("X-Real-IP", realIP)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
	return got
}
