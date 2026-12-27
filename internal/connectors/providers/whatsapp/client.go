package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// graphVersion is a release of the Graph API. Meta keeps each for about two years: look at this one again before 2028. The
// paths and fields used here are those of v25.0 in a published client (@great-detail/whatsapp 9.2.0 on npm).
const graphVersion = "v25.0"

const graphAPIBaseURL = "https://graph.facebook.com/" + graphVersion

// client speaks to the Cloud API with the secret of one connection.
type client struct {
	Credentials
	httpClient  *http.Client
	baseURL     string
	retryPolicy connectors.RetryPolicy
}

func newClient(credentials Credentials, options connectors.ProviderOptions) *client {
	c := &client{Credentials: credentials, httpClient: options.HTTPClientOrDefault(), baseURL: graphAPIBaseURL, retryPolicy: options.RetryPolicyOrDefault()}
	if base := strings.TrimSpace(options.BaseURL); base != "" {
		c.baseURL = strings.TrimRight(base, "/")
	}
	return c
}

// get asks for something, again if there is no answer.
func (c *client) get(ctx context.Context, path string, query url.Values, answer any) error {
	return c.call(ctx, http.MethodGet, path, query, "", nil, c.retryPolicy, answer)
}

// post does something once: the Cloud API has no key by which it knows a request that it has had before.
func (c *client) post(ctx context.Context, path string, body, answer any) error {
	sent, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("whatsapp: write request: %w", err)
	}
	return c.call(ctx, http.MethodPost, path, nil, "application/json", sent, connectors.RetryPolicy{MaxAttempts: 1}, answer)
}

// call returns a *connectors.MessageFailure for whatever is not an answer of the 200s.
func (c *client) call(ctx context.Context, method, path string, query url.Values, kind string, body []byte, policy connectors.RetryPolicy, answer any) error {
	if query == nil {
		query = url.Values{}
	}
	if c.AppSecret != "" {
		// With it nobody can use a token that has got out, and a wrong secret, by which every notice would be refused, is found at once.
		query.Set("appsecret_proof", sign(c.AppSecret, []byte(c.AccessToken)))
	}
	headers := http.Header{"Authorization": {"Bearer " + c.AccessToken}, "Accept": {"application/json"}}
	if kind != "" {
		headers.Set("Content-Type", kind)
	}
	resp, received, err := connectors.DoWithRetry(ctx, c.httpClient, method, c.baseURL+path+"?"+query.Encode(), body, headers, policy)
	if err != nil {
		return noAnswer(method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return refused(method, resp.StatusCode, resp.Header.Get("Retry-After"), received)
	}
	if json.Unmarshal(received, answer) != nil {
		return &connectors.MessageFailure{Reason: connectors.ReasonUnclear, Said: "whatsapp: the answer cannot be read"}
	}
	return nil
}

func sign(secret string, text []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(text)
	return hex.EncodeToString(mac.Sum(nil))
}

// noAnswer is the failure of a request that got none. Only if there was no connection is it clear that nothing was done.
func noAnswer(method string, err error) error {
	var address *url.Error
	if errors.As(err, &address) {
		err = address.Err // the address contains a proof of the secret
	}
	failure := &connectors.MessageFailure{Reason: connectors.ReasonUnclear, Said: shared.CleanText("whatsapp: no answer: "+err.Error(), 300)}
	var dial *net.OpError
	if method == http.MethodGet || errors.As(err, &dial) && dial.Op == "dial" {
		failure.Reason, failure.Again = connectors.ReasonServer, 2*time.Minute
	}
	return failure
}

// graphError is what Meta says, as the answer to a request or in a notice about a message.
type graphError struct {
	Code    int    `json:"code"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Data    struct {
		Details string `json:"details"`
	} `json:"error_data"`
}

func (e graphError) said() string {
	text := e.Message
	if text == "" {
		text = e.Title
	}
	if e.Data.Details != "" && !strings.Contains(text, e.Data.Details) {
		text += " – " + e.Data.Details
	}
	return fmt.Sprintf("%d: %s", e.Code, withoutNumbers(shared.CleanText(text, 300)))
}

func refused(method string, status int, retryAfter string, received []byte) error {
	var answer struct {
		Error graphError `json:"error"`
	}
	if json.Unmarshal(received, &answer) != nil || answer.Error.Code == 0 && answer.Error.Message == "" {
		// Something between us and Meta has answered.
		failure := &connectors.MessageFailure{Reason: connectors.ReasonOther, Said: fmt.Sprintf("whatsapp: status %d: %s", status, withoutNumbers(shared.CleanText(strings.TrimSpace(string(received)), 300)))}
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			failure.Reason = connectors.ReasonToken
		case status == http.StatusTooManyRequests:
			failure.Reason, failure.Again = connectors.ReasonLimit, wait(retryAfter, time.Minute)
		case status >= 500 && method != http.MethodGet:
			failure.Reason = connectors.ReasonUnclear
		case status >= 500:
			failure.Reason, failure.Again = connectors.ReasonServer, wait(retryAfter, 2*time.Minute)
		}
		return failure
	}
	reason, again := meaning(answer.Error.Code)
	if reason == connectors.ReasonOther {
		switch {
		case status == http.StatusTooManyRequests:
			reason, again = connectors.ReasonLimit, time.Minute
		case status >= 500:
			reason, again = connectors.ReasonServer, 2*time.Minute
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			reason = connectors.ReasonToken
		}
	}
	if again > 0 {
		again = wait(retryAfter, again)
	}
	return &connectors.MessageFailure{Reason: reason, Code: answer.Error.Code, Said: "whatsapp: " + answer.Error.said(), Again: again}
}

func wait(retryAfter string, otherwise time.Duration) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 && seconds < 86400 {
		return max(time.Duration(seconds)*time.Second, otherwise)
	}
	return otherwise
}

// meaning says what a code of the Cloud API means for the message, and when it can be sent again. Handling them by code, and
// not by status, is what Meta asks for.
func meaning(code int) (string, time.Duration) {
	switch code {
	case 0, 3, 10, 190, 131005:
		return connectors.ReasonToken, 0
	case 131042:
		return connectors.ReasonPayment, 0
	case 368, 130497, 131031, 131037, 131045, 133000, 133005, 133006, 133008, 133009, 133010, 133015, 134011:
		return connectors.ReasonAccount, 0
	case 4, 80007, 130429:
		return connectors.ReasonLimit, time.Minute
	case 131048: // of the number, because people have blocked or reported it
		return connectors.ReasonLimit, 15 * time.Minute
	case 131056:
		return connectors.ReasonPair, time.Minute
	case 132000, 132001, 132005, 132007, 132012, 132015, 132016, 132018, 132068, 132069:
		return connectors.ReasonTemplate, 0
	case 131021, 131026, 131030:
		return connectors.ReasonRecipient, 0
	case 131050:
		return connectors.ReasonStopped, 0
	case 130472, 131049:
		return connectors.ReasonHeld, 0
	case 131043:
		return connectors.ReasonAsleep, 0
	case 1, 2, 131000, 131016, 131057, 133004:
		return connectors.ReasonServer, 2 * time.Minute
	}
	if code >= 200 && code <= 299 {
		return connectors.ReasonToken, 0
	}
	return connectors.ReasonOther, 0
}

var longNumber = regexp.MustCompile(`[0-9]{8,}`)

// withoutNumbers hides what may be the number of a person in what Meta says.
func withoutNumbers(text string) string { return longNumber.ReplaceAllString(text, "•••") }
