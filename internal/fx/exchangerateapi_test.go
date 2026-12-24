package fx

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeProvider answers like the provider: units of each currency for one
// dollar, under another name when the request has a key.
func fakeProvider(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/USD":
			_, _ = w.Write([]byte(`{"result":"success","time_last_update_unix":1798070400,"rates":{"USD":1,"IDR":16300.5,"EUR":0.92,"JPY":155.25}}`))
		case "/key/history/USD/2026/12/1":
			_, _ = w.Write([]byte(`{"result":"success","conversion_rates":{"USD":1,"IDR":16000}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestProviderRatesAreWorthInTheBaseCurrency(t *testing.T) {
	server := fakeProvider(t)
	provider := NewExchangeRateAPI(ProviderConfig{BaseURL: server.URL})
	set, err := provider.DailyRates(t.Context(), "IDR", time.Now())
	require.NoError(t, err)
	require.Equal(t, "16300.5000000000", set.Rates["USD"].String())
	require.Equal(t, "17717.9347826087", set.Rates["EUR"].String())
	require.NotContains(t, set.Rates, "IDR", "the table refuses a currency in itself")
	quote, err := set.Quote("USD")
	require.NoError(t, err)
	amount, err := CalculateBaseAmount(MustDecimal("1000"), quote.Rate)
	require.NoError(t, err)
	require.Equal(t, "16300500.0000000000", amount.String())

	set, err = provider.DailyRates(t.Context(), "USD", time.Now())
	require.NoError(t, err)
	require.Equal(t, "1.0869565217", set.Rates["EUR"].String())
	require.Equal(t, "0.0000613478", set.Rates["IDR"].String())

	_, err = provider.DailyRates(t.Context(), "XAU", time.Now())
	require.ErrorIs(t, err, ErrRateNotFound)

	withKey := NewExchangeRateAPI(ProviderConfig{BaseURL: server.URL, APIKey: "key"})
	set, err = withKey.DailyRates(t.Context(), "IDR", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, "16000.0000000000", set.Rates["USD"].String())
}
