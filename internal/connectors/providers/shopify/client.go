package shopify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// apiVersion is a release of the Admin API, of which Shopify makes one in each quarter and keeps each for about a year:
// look at this one again before July 2027. The paths and fields used here are those of rest/admin/2026-07 in Shopify's own
// library (@shopify/shopify-api 15.2.0).
const apiVersion = "2026-07"

const (
	attempts    = 3                // while the shop does not answer
	busyTries   = 5                // while it asks to wait
	longestWait = 10 * time.Second // that is waited here; the caller comes back after a longer one
)

// Client speaks to one shop.
type Client struct {
	shopURL     string
	accessToken string
	httpClient  *http.Client
	retryPolicy connectors.RetryPolicy
}

func newClient(shopURL, accessToken string, options connectors.ProviderOptions) *Client {
	return &Client{
		shopURL:     strings.TrimRight(shopURL, "/"),
		accessToken: accessToken,
		httpClient:  options.HTTPClientOrDefault(),
		retryPolicy: options.RetryPolicyOrDefault(),
	}
}

func (c *Client) get(ctx context.Context, path string, query url.Values, answer any) error {
	_, err := c.page(ctx, path, query, answer)
	return err
}

// page is get for a list, of which the shop gives a part at a time. It returns what to ask for the next one, or nil.
func (c *Client) page(ctx context.Context, path string, query url.Values, answer any) (url.Values, error) {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	header, err := c.send(ctx, http.MethodGet, path, nil, true, answer)
	if err != nil {
		return nil, err
	}
	for _, link := range strings.Split(header.Get("Link"), ",") {
		address, what, _ := strings.Cut(link, ";")
		if !strings.Contains(what, `rel="next"`) {
			continue
		}
		// Of the address only what it asks for: where the shop is, is known.
		if next, err := url.Parse(strings.Trim(strings.TrimSpace(address), "<>")); err == nil && next.Query().Get("page_info") != "" {
			return next.Query(), nil
		}
	}
	return nil, nil
}

// call asks the shop for something. again says that asking twice does the same as asking once; otherwise it is asked twice
// only if the shop has said that it did nothing. An answer other than of the 200s is an error: connectors.ErrRefused if the
// shop has definitely not done it, connectors.TooBusy if it wants to be left alone.
func (c *Client) call(ctx context.Context, method, path string, body any, again bool, answer any) error {
	_, err := c.send(ctx, method, path, body, again, answer)
	return err
}

func (c *Client) send(ctx context.Context, method, path string, body any, again bool, answer any) (http.Header, error) {
	var sent []byte
	if body != nil {
		var err error
		if sent, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("shopify: write request: %w", err)
		}
	}
	headers := http.Header{
		"Accept":                 {"application/json"},
		"Content-Type":           {"application/json"},
		"X-Shopify-Access-Token": {c.accessToken},
	}
	once := c.retryPolicy
	once.MaxAttempts = 1
	for failed, busy := 0, 0; ; {
		resp, received, err := connectors.DoWithRetry(ctx, c.httpClient, method, c.shopURL+"/admin/api/"+apiVersion+path, sent, headers, once)
		switch {
		case err != nil:
			err = fmt.Errorf("shopify: the shop does not answer: %w", err)
		case resp.StatusCode == http.StatusTooManyRequests:
			wait := time.Second
			// They write 2.0.
			if seconds, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && seconds >= 0 && seconds < 86400 {
				wait = time.Duration(seconds * float64(time.Second))
			}
			if busy++; busy >= busyTries || wait > longestWait {
				return nil, fmt.Errorf("shopify: %w", connectors.TooBusy{For: wait})
			}
			if err := pause(ctx, wait); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode >= 500:
			err = said(resp.StatusCode, received)
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			return nil, said(resp.StatusCode, received)
		case answer == nil:
			return resp.Header, nil
		default:
			if err := json.Unmarshal(connectors.Storable(received), answer); err != nil {
				return nil, fmt.Errorf("shopify: %w", connectors.ErrShopUnreadable)
			}
			return resp.Header, nil
		}
		if failed++; !again || failed >= attempts || ctx.Err() != nil {
			return nil, err
		}
		if err := pause(ctx, min(c.retryPolicy.BaseDelay<<(failed-1), c.retryPolicy.MaxDelay)); err != nil {
			return nil, err
		}
	}
}

func pause(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// said is the error of an answer with a status that is not good.
func said(status int, received []byte) error {
	text := shared.CleanText(strings.TrimSpace(string(received)), 300)
	switch status {
	case http.StatusNotFound:
		return fmt.Errorf("shopify: %w (404: %s)", connectors.ErrShopLacks, text)
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusLocked:
		return fmt.Errorf("shopify: %w (%d: %s)", connectors.ErrShopShut, status, text)
	}
	return connectors.Refused(status, fmt.Errorf("shopify: the shop answered %d: %s", status, text))
}

// verifyWebhookSignature validates the HMAC-SHA256 signature from Shopify webhooks.
func verifyWebhookSignature(secret, signature string, payload []byte) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}
