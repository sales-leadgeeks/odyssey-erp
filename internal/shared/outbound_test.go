package shared

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPublicHTTPClientStaysOutOfTheNetworkOfTheServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	_, err := PublicHTTPClient(time.Second).Get(server.URL)
	require.ErrorIs(t, err, ErrPrivateAddress)

	for address, public := range map[string]bool{
		"8.8.8.8": true, "2001:4860:4860::8888": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "0.0.0.0": false, "::ffff:127.0.0.1": false, "fd00::1": false, "fe80::1": false, "224.0.0.1": false,
	} {
		require.Equal(t, public, publicAddress(netip.MustParseAddr(address)), address)
	}
}
