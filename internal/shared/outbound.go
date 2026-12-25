package shared

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// ErrPrivateAddress is returned for a connection to a machine that is not on the public
// internet.
var ErrPrivateAddress = errors.New("shared: address is not public")

// carrierNAT is shared address space (RFC 6598), which netip does not call private.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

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
	return address.IsGlobalUnicast() && !address.IsPrivate() && !carrierNAT.Contains(address)
}
