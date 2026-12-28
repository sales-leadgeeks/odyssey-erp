package connectors

import (
	"encoding/base64"
	"errors"
	"fmt"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestProvidersDoNotRepeatSecrets: what they say is shown, stored and sent.
func TestProvidersDoNotRepeatSecrets(t *testing.T) {
	t.Setenv("APP_MASTER_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	vault, err := shared.NewVault()
	if err != nil || vault == nil {
		t.Fatal(vault, err)
	}
	for secret, texts := range map[string]map[string]string{
		`{"access_token":"EAAB-1/2","app_secret":"EAAB","phone_number_id":"6281","shop_url":"https://toko.example","private_key":"-----BEGIN\nabc-----"}`: {
			"Malformed access token EAAB-1/2 of 6281": "Malformed access token […] of 6281", // the longer one first
			"token=EAAB-1%2F2&x=1":                    "token=[…]&x=1",
			`{"key":"-----BEGIN\nabc-----"}`:          `{"key":"[…]"}`,
			"https://toko.example does not answer":    "https://toko.example does not answer",
		},
		`{"api_key":"KEY","api_secret":"SECRET"}`: {"401 for authorization: Basic S0VZOlNFQ1JFVA==": "401 for authorization: Basic […]",
			"Basic authentication required, or Bearer authorization.": "Basic authentication required, or Bearer authorization.", "bearer  authenticationX1": "bearer […]"},
		"sk_live_1":               {"Invalid API Key provided: sk_live_1": "Invalid API Key provided: […]"},
		`{"api_key":"x","n":123}`: {"x marks 123": "x marks 123"},
	} {
		conn := Connection{}
		if err := conn.SetCredentials(vault, secret); err != nil {
			t.Fatal(err)
		}
		for text, want := range texts {
			if got := withoutSecrets(vault, &conn, text); got != want {
				t.Errorf("%q became %q", text, got)
			}
		}
	}
}

// TestOnlySomeAnswersAreRefusals: after the others nobody knows whether money has moved.
func TestOnlySomeAnswersAreRefusals(t *testing.T) {
	cause := errors.New("no")
	for status, want := range map[int]bool{0: false, 200: false, 302: false, 400: true, 401: true, 404: true, 406: false, 408: false, 409: false, 412: true, 422: true, 425: false, 429: false, 500: false, 503: false} {
		err := fmt.Errorf("refund: %w", Refused(status, cause))
		if errors.Is(err, ErrRefused) != want || !errors.Is(err, cause) || err.Error() != "refund: no" {
			t.Errorf("%d: %v, refused %v", status, err, errors.Is(err, ErrRefused))
		}
	}
}
