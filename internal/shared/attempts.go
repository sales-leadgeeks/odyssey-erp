package shared

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"time"

	"github.com/redis/go-redis/v9"
)

// Attempts counts what may only happen so often. Counting comes before the
// attempt, so that many at once cannot slip through together. A nil *Attempts
// counts nothing; only tests use that.
type Attempts struct{ client *redis.Client }

// Add counts one attempt in the window that the first one opened.
func (a *Attempts) Add(ctx context.Context, key string, window time.Duration) (int64, error) {
	if a == nil {
		return 0, nil
	}
	key = "attempts:" + key
	pipe := a.client.TxPipeline()
	pipe.SetNX(ctx, key, 0, window)
	count := pipe.Incr(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return count.Val(), nil
}

// Forget starts over, after a success.
func (a *Attempts) Forget(ctx context.Context, key string) error {
	if a == nil {
		return nil
	}
	return a.client.Del(ctx, "attempts:"+key).Err()
}

// TakeBack uncounts one attempt that turned out to be right.
func (a *Attempts) TakeBack(ctx context.Context, key string) error {
	if a == nil {
		return nil
	}
	return a.client.Decr(ctx, "attempts:"+key).Err()
}

// Digest is what is stored of a value that must not be readable in storage.
func Digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// ClientNetwork returns whom to count for a remote address: the address, or for
// IPv6 the /64 that one customer gets.
func ClientNetwork(remoteAddr string) string {
	addr, err := netip.ParseAddr(remoteAddr)
	if err != nil {
		withPort, err := netip.ParseAddrPort(remoteAddr)
		if err != nil {
			return remoteAddr
		}
		addr = withPort.Addr()
	}
	addr = addr.Unmap()
	if addr.Is6() {
		network, _ := addr.Prefix(64)
		return network.String()
	}
	return addr.String()
}
