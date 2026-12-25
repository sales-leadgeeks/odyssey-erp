package shared

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// ErrPrivateAddress is returned for a connection to a machine that is not on the public
// internet.
var ErrPrivateAddress = errors.New("shared: address is not public")

// reserved are the ranges that netip calls neither private nor local, but that lead to no
// machine on the internet, or to an IPv4 address that is hidden in them.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// nat64 is how a server without IPv4 reaches IPv4 addresses: the last four bytes are one.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// PublicHTTPClient is for addresses that a user of the program has entered. It looks at the
// address that a name stands for when it connects, so neither a name nor a redirect leads
// into the network of the server. It follows no redirects and uses no proxy.
func PublicHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout, ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if !publicAddress(target.Addr()) {
			return fmt.Errorf("%w: %s", ErrPrivateAddress, target.Addr())
		}
		return nil
	}}
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: timeout, MaxIdleConnsPerHost: 1, IdleConnTimeout: time.Minute, ForceAttemptHTTP2: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func publicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if nat64.Contains(address) {
		bytes := address.As16()
		return publicAddress(netip.AddrFrom4([4]byte(bytes[12:])))
	}
	return address.IsGlobalUnicast() && !address.IsPrivate() && !slices.ContainsFunc(reserved, func(p netip.Prefix) bool { return p.Contains(address) })
}
