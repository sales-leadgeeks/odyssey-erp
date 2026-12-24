package signin

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func newTestChecker(t *testing.T) (*Checker, *miniredis.Miniredis) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewChecker(shared.NewSessionManager(client, "s", "", time.Hour, false).Attempts(), nil, nil), mr
}

func TestPasswordAttempts(t *testing.T) {
	c, mr := newTestChecker(t)
	hashed, err := bcrypt.GenerateFromPassword([]byte("right"), bcrypt.MinCost)
	require.NoError(t, err)
	ctx, hash := context.Background(), string(hashed)
	for range passwordAttempts - 1 {
		require.ErrorIs(t, c.Password(ctx, "me", hash, "wrong"), ErrWrongPassword)
	}
	require.NoError(t, c.Password(ctx, "me", hash, "right"), "the right one starts over")
	for range passwordAttempts {
		require.ErrorIs(t, c.Password(ctx, "me", hash, "wrong"), ErrWrongPassword)
	}
	require.ErrorIs(t, c.Password(ctx, "me", hash, "right"), ErrTooManyAttempts)
	require.NoError(t, c.Password(ctx, "somebody else", hash, "right"))
	mr.FastForward(attemptWindow)
	require.NoError(t, c.Password(ctx, "me", hash, "right"))

	// An account that does not exist: no password fits, not even an empty one.
	require.ErrorIs(t, c.Password(ctx, "nobody", "", ""), ErrWrongPassword)
	require.ErrorIs(t, c.Password(ctx, "nobody", "", "right"), ErrWrongPassword)
}

func TestCodesFitOneStepEitherWay(t *testing.T) {
	c, _ := newTestChecker(t)
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "x", AccountName: "x"})
	require.NoError(t, err)
	now := time.Unix(1_800_000_000, 0)
	c.now = func() time.Time { return now }
	for steps, want := range map[int]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		at := now.Add(time.Duration(steps) * codePeriod * time.Second)
		code, err := totp.GenerateCode(key.Secret(), at)
		require.NoError(t, err)
		step, ok := c.match(key.Secret(), code)
		require.Equal(t, want, ok, "%d steps", steps)
		if ok {
			require.Equal(t, at.Unix()/codePeriod, step)
		}
	}
	_, ok := c.match("", "000000")
	require.False(t, ok, "an account without a secret has no code")
}

func TestASealedSecretNeedsItsKey(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", "one")
	vault, err := shared.NewVault()
	require.NoError(t, err)
	cipher, err := vault.EncryptSecure("SECRET")
	require.NoError(t, err)
	t.Setenv("APP_MASTER_KEY", "another")
	other, err := shared.NewVault()
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		vault  *shared.Vault
		stored string
		want   error
	}{
		"sealed":             {vault, sealed + cipher, nil},
		"as it was before":   {nil, "SECRET", nil},
		"sealed with no key": {nil, sealed + cipher, ErrUnavailable},
		"sealed otherwise":   {other, sealed + cipher, ErrUnavailable},
	} {
		plain, err := NewChecker(nil, tc.vault, nil).open(context.Background(), 1, tc.stored)
		require.ErrorIs(t, err, tc.want, name)
		if tc.want == nil {
			require.Equal(t, "SECRET", plain, name)
		}
	}
}
