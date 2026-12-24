package shared

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// TestAWindowAlwaysCloses: whatever happens in between, a count ends with its
// window, and nobody stays locked out.
func TestAWindowAlwaysCloses(t *testing.T) {
	store := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	defer func() { _ = client.Close() }()
	attempts, ctx := &Attempts{client: client}, context.Background()
	add := func() int64 {
		n, err := attempts.Add(ctx, "k", time.Minute)
		require.NoError(t, err)
		return n
	}
	require.EqualValues(t, 1, add())
	store.FastForward(40 * time.Second)
	require.EqualValues(t, 2, add(), "in the window of the first")
	require.NoError(t, attempts.TakeBack(ctx, "k"))
	require.EqualValues(t, 2, add())
	store.FastForward(21 * time.Second)
	require.NoError(t, attempts.TakeBack(ctx, "k"), "the window closed while the password was checked")
	require.False(t, store.Exists("attempts:k"))
	require.EqualValues(t, 1, add())
	store.FastForward(time.Minute)
	require.EqualValues(t, 1, add())

	// A count without an end, as an earlier build could leave behind.
	require.NoError(t, store.Set("attempts:k", "40"))
	require.EqualValues(t, 41, add())
	store.FastForward(time.Minute)
	require.EqualValues(t, 1, add())
}
