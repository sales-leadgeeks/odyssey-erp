//go:build integration

package fx

import (
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// TestFetchedRatesCanBeStoredAndUsed goes from the provider to an amount.
func TestFetchedRatesCanBeStoredAndUsed(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	repo := NewRepository(pool)
	service := &Service{Provider: NewExchangeRateAPI(ProviderConfig{BaseURL: fakeProvider(t).URL, Source: "SUITE"}), Repo: repo}
	_, err = pool.Exec(t.Context(), `DELETE FROM fx_daily_rates WHERE rate_date >= CURRENT_DATE - 60`)
	require.NoError(t, err)
	today := time.Now()
	_, err = service.FetchDailyRates(t.Context(), "IDR", today, false)
	require.NoError(t, err)
	resolver := Resolver{Repo: repo, MaxAge: 48 * time.Hour}
	quote, err := resolver.Resolve(t.Context(), "IDR", "USD", today)
	require.NoError(t, err)
	amount, err := CalculateBaseAmount(MustDecimal("1000"), quote.Rate)
	require.NoError(t, err)
	require.Equal(t, "16300500.0000000000", amount.String())

	// The other way round it is the inverse.
	quote, err = resolver.Resolve(t.Context(), "USD", "IDR", today)
	require.NoError(t, err)
	require.Equal(t, "0.0000613478", quote.Rate.String())

	// A rate entered today for last month is good for last month only.
	past := today.AddDate(0, 0, -30)
	_, err = pool.Exec(t.Context(), `INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','SGD',$1,12000,'SUITE')`, past)
	require.NoError(t, err)
	_, err = resolver.Resolve(t.Context(), "IDR", "SGD", past)
	require.NoError(t, err)
	_, err = resolver.Resolve(t.Context(), "IDR", "SGD", past.AddDate(0, 0, 10))
	require.ErrorIs(t, err, ErrRateStale)
	_, err = resolver.Resolve(t.Context(), "IDR", "SGD", today)
	require.ErrorIs(t, err, ErrRateStale, "although it was entered today")
}
