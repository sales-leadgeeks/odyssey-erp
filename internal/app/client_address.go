package app

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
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

// clientAddress puts the address of the visitor into r.RemoteAddr. Behind proxies
// that is the last entry of X-Forwarded-For that is not a proxy of ours: each
// proxy appends who asked it, and whatever stands before was sent by the visitor
// and can be anything. X-Real-IP is used when there is no such list. A request
// that does not come from a trusted proxy is taken as it comes.
func clientAddress(trusted []netip.Prefix, logger *slog.Logger) func(http.Handler) http.Handler {
	ours := func(addr netip.Addr) bool {
		for _, network := range trusted {
			if network.Contains(addr) {
				return true
			}
		}
		return false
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
					addr, err := netip.ParseAddr(strings.TrimSpace(entries[i]))
					if err != nil {
						break // what stands before it is not to be believed either
					}
					client = addr.Unmap()
					if !ours(client) {
						break
					}
				}
			} else if addr, err := netip.ParseAddr(strings.TrimSpace(realIP)); err == nil {
				client = addr.Unmap()
			}
			r.RemoteAddr = client.String()
			next.ServeHTTP(w, r)
		})
	}
}
