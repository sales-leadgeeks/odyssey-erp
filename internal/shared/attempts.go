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

// Both are one step in Redis, because a window can close between two. Counting
// opens a window whenever there is none, so no count stays for good, and nothing is
// taken back from a window that has closed.
var (
	addAttempt = redis.NewScript(`local n = redis.call('INCR', KEYS[1])
if redis.call('PTTL', KEYS[1]) < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)
	takeBackAttempt = redis.NewScript(`if tonumber(redis.call('GET', KEYS[1]) or 0) > 0 then return redis.call('DECR', KEYS[1]) end
return 0`)
)

// Add counts one attempt in the window that the first one opened.
func (a *Attempts) Add(ctx context.Context, key string, window time.Duration) (int64, error) {
	if a == nil {
		return 0, nil
	}
	return addAttempt.Run(ctx, a.client, []string{"attempts:" + key}, window.Milliseconds()).Int64()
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
	return takeBackAttempt.Run(ctx, a.client, []string{"attempts:" + key}).Err()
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
