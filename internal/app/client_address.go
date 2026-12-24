package app

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
)

// parseTrustedProxies reads TRUSTED_PROXIES, a list of networks.
func parseTrustedProxies(list []string) ([]netip.Prefix, error) {
	var networks []netip.Prefix
	for _, text := range list {
		if text = strings.TrimSpace(text); text == "" {
			continue
		}
		network, err := netip.ParsePrefix(text)
		if err != nil {
			addr, addrErr := netip.ParseAddr(text)
			if addrErr != nil {
				return nil, fmt.Errorf("TRUSTED_PROXIES: %q is no network such as 10.0.0.0/8", text)
			}
			network = netip.PrefixFrom(addr, addr.BitLen())
		}
		networks = append(networks, network.Masked())
	}
	return networks, nil
}

// nearbyProxies are believed when TRUSTED_PROXIES is not set.
var nearbyProxies = mustParseProxies("127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7")

func mustParseProxies(list ...string) []netip.Prefix {
	networks, err := parseTrustedProxies(list)
	if err != nil {
		panic(err)
	}
	return networks
}

// forwardedAddress reads an entry of X-Forwarded-For; some proxies add the port.
func forwardedAddress(entry string) (netip.Addr, bool) {
	entry = strings.TrimSpace(entry)
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]"))
	if err != nil {
		withPort, portErr := netip.ParseAddrPort(entry)
		if portErr != nil {
			return netip.Addr{}, false
		}
		addr = withPort.Addr()
	}
	return addr.Unmap(), true
}

// clientAddress puts the address of the visitor into r.RemoteAddr. Behind proxies
// that is the last entry of X-Forwarded-For that is not a proxy of ours: each
// proxy appends who asked it, and whatever stands before was sent by the visitor
// and can be anything. X-Real-IP is used when there is no such list. A request
// that does not come from a trusted proxy is taken as it comes.
//
// Without a list of proxies a private address is believed as the peer, but not
// passed over in the header: it may as well be somebody in the office, who could
// then name any address. The last entry counts, so there is one proxy.
func clientAddress(trusted []netip.Prefix, logger *slog.Logger) func(http.Handler) http.Handler {
	listed := len(trusted) > 0
	if !listed {
		trusted = nearbyProxies
	}
	ours := func(addr netip.Addr) bool {
		return slices.ContainsFunc(trusted, func(network netip.Prefix) bool { return network.Contains(addr) })
	}
	var warn sync.Once
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			forwarded, realIP := strings.Join(r.Header.Values("X-Forwarded-For"), ","), r.Header.Get("X-Real-IP")
			if forwarded == "" && realIP == "" {
				next.ServeHTTP(w, r)
				return
			}
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			peer, err := netip.ParseAddr(host)
			if err != nil || !ours(peer.Unmap()) {
				warn.Do(func() {
					logger.Warn("a request that names a forwarded address does not come from a proxy in TRUSTED_PROXIES; the limits on requests and sign-ins count its own address", slog.String("peer", host))
				})
				next.ServeHTTP(w, r)
				return
			}
			client := peer.Unmap()
			if forwarded != "" {
				entries := strings.Split(forwarded, ",")
				for i := len(entries) - 1; i >= 0; i-- {
					addr, ok := forwardedAddress(entries[i])
					if !ok {
						break // what stands before it is not to be believed either
					}
					client = addr
					if !listed || !ours(client) {
						break
					}
				}
			} else if addr, ok := forwardedAddress(realIP); ok {
				client = addr
			}
			r.RemoteAddr = client.String()
			next.ServeHTTP(w, r)
		})
	}
}
