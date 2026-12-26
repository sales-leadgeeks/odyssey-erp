package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// webhookHelp describes subscriptions in the description of the API.
func webhookHelp() string {
	names := make([]string, len(Events))
	for i, event := range Events {
		names[i] = event.Type
	}
	return "Subscribe an HTTPS address to one event_type, with a secret for signatures. Events: " + strings.Join(names, ", ")
}

// subscribe adds an address for events, which share a secret. It returns the number of the last one.
func (h *Handler) subscribe(ctx context.Context, companyID, userID int64, events []string, address, secret string) (id int64, err error) {
	for _, event := range events {
		if !known(event) {
			return 0, shared.NewValidationError("", "Pilih peristiwa yang ada / Choose an event that exists")
		}
	}
	endpoint, err := url.Parse(strings.TrimSpace(address))
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return 0, shared.NewValidationError("", "Isi alamat yang diawali https:// / Enter an address that begins with https://")
	}
	if len(events) == 0 || strings.TrimSpace(secret) == "" {
		return 0, shared.NewValidationError("", "Pilih peristiwanya / Choose the events")
	}
	if h.vault == nil {
		return 0, errors.New("api: APP_MASTER_KEY is not configured")
	}
	sealed, err := h.vault.EncryptSecure(secret)
	if err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		for _, event := range events {
			if err := tx.QueryRow(ctx, `INSERT INTO webhook_subscriptions(company_id,event_type,endpoint,secret_ciphertext,created_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, companyID, event, endpoint.String(), sealedBy+sealed, userID).Scan(&id); err != nil {
				return err
			}
			if err := audit(ctx, tx, companyID, userID, "create", "webhook", id, map[string]any{"event": event, "host": endpoint.Host}); err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

// sealedBy stands before a secret that the vault has sealed.
const sealedBy = "vault:"

// open returns the secret of a subscription. One of an earlier release is sealed again with the vault, so that the
// secret of sessions can be changed.
func (h *Handler) open(ctx context.Context, companyID, subscription int64, sealed string) (string, error) {
	if text, ok := strings.CutPrefix(sealed, sealedBy); ok {
		if h.vault == nil {
			return "", errors.New("api: APP_MASTER_KEY is not configured")
		}
		return h.vault.DecryptSecure(text)
	}
	secret, err := openEarlier(h.before, sealed)
	if err != nil || h.vault == nil {
		return secret, err
	}
	if text, err := h.vault.EncryptSecure(secret); err == nil {
		_, _ = h.pool.Exec(ctx, `UPDATE webhook_subscriptions SET secret_ciphertext=$2 WHERE id=$1 AND secret_ciphertext=$3 AND company_id=$4`, subscription, sealedBy+text, sealed, companyID)
	}
	return secret, nil
}

func openEarlier(with []byte, encoded string) (string, error) {
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256(with)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	size := gcm.NonceSize()
	if len(with) == 0 || len(raw) < size {
		return "", errors.New("api: invalid webhook secret")
	}
	plain, err := gcm.Open(nil, raw[:size], raw[size:], nil)
	return string(plain), err
}

// webhookTimeout is how long an address may take to answer.
const webhookTimeout = 10 * time.Second

// WebhookClient sends webhooks. Their addresses are entered by users of the API.
func WebhookClient() *http.Client { return shared.PublicHTTPClient(webhookTimeout) }

type delivery struct {
	id, subscription int64
	companyID        int64
	eventID          uuid.UUID
	payload          []byte
	endpoint, secret string
	attempts         int
}

// DeliverDue sends up to limit webhook deliveries that are due, and returns how many were
// tried. What goes wrong with one of them is stored with it, and concerns no other.
func (h *Handler) DeliverDue(ctx context.Context, client *http.Client, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	// What was sent is of no use any more, and names people.
	if _, err := h.pool.Exec(ctx, `DELETE FROM webhook_deliveries WHERE delivered_at<NOW()-INTERVAL '30 days'`); err != nil {
		return 0, err
	}
	for count := range limit {
		var d delivery
		// Leased while it is sent: longer than an address may take to answer.
		err := h.pool.QueryRow(ctx, `UPDATE webhook_deliveries d SET next_attempt_at=NOW()+INTERVAL '5 minutes'
			FROM webhook_subscriptions s
			WHERE s.id=d.subscription_id AND d.id=(
				SELECT w.id FROM webhook_deliveries w JOIN webhook_subscriptions a ON a.id=w.subscription_id AND a.active
				WHERE w.delivered_at IS NULL AND w.dead_lettered_at IS NULL AND COALESCE(w.next_attempt_at,NOW())<=NOW()
				ORDER BY w.next_attempt_at NULLS FIRST, w.id LIMIT 1 FOR UPDATE OF w SKIP LOCKED)
			RETURNING d.id,d.subscription_id,s.company_id,d.event_id,d.payload,s.endpoint,s.secret_ciphertext,d.attempt_count`).Scan(&d.id, &d.subscription, &d.companyID, &d.eventID, &d.payload, &d.endpoint, &d.secret, &d.attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return count, nil
		}
		if err != nil {
			return count, err
		}
		status, err := h.send(ctx, client, d)
		if err == nil {
			_, err = h.pool.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=attempt_count+1,response_status=$1,delivered_at=NOW(),last_error=NULL WHERE id=$2`, status, d.id)
		} else {
			attempt := d.attempts + 1
			delay := time.Duration(1<<min(attempt, 6)) * time.Minute
			_, err = h.pool.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=$1,response_status=NULLIF($2,0),last_error=$3,next_attempt_at=$4,
				dead_lettered_at=CASE WHEN $1>=8 THEN NOW() END WHERE id=$5`, attempt, status, shared.CleanText(err.Error(), 500), time.Now().Add(delay), d.id)
		}
		if err != nil {
			return count, err
		}
	}
	return limit, nil
}

// send makes one request. Anything but an answer of the 200s is an error.
func (h *Handler) send(ctx context.Context, client *http.Client, d delivery) (int, error) {
	secret, err := h.open(ctx, d.companyID, d.subscription, d.secret)
	if err != nil {
		return 0, fmt.Errorf("api: webhook secret: %w", err)
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint, bytes.NewReader(d.payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Odyssey-Event-ID", d.eventID.String())
	req.Header.Set("X-Odyssey-Timestamp", timestamp)
	req.Header.Set("X-Odyssey-Signature", SignWebhook(secret, d.payload, timestamp))
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10) // enough to use the connection again
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("api: webhook answered %s", resp.Status)
	}
	return resp.StatusCode, nil
}
