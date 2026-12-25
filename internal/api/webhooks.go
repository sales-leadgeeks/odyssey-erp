package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (h *Handler) decryptSecret(encoded string) (string, error) {
	if len(h.encryptionKey) == 0 {
		return "", fmt.Errorf("api: webhook encryption key is not configured")
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	key := sha256Key(h.encryptionKey)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	size := gcm.NonceSize()
	if len(raw) < size {
		return "", fmt.Errorf("api: invalid webhook secret")
	}
	plain, err := gcm.Open(nil, raw[:size], raw[size:], nil)
	return string(plain), err
}

func sha256Key(value []byte) [32]byte { return sha256.Sum256(value) }

// Publish enqueues deliveries only after the caller's source transaction has committed.
func (h *Handler) Publish(ctx context.Context, companyID int64, eventType string, payload any) error {
	eventID := uuid.New()
	body, err := json.Marshal(map[string]any{"event_id": eventID.String(), "event_type": eventType, "occurred_at": time.Now().UTC(), "company_id": companyID, "schema_version": "1.0", "aggregate": payload})
	if err != nil {
		return err
	}
	_, err = h.pool.Exec(ctx, `INSERT INTO webhook_deliveries(subscription_id,event_id,payload,next_attempt_at) SELECT id,$1,$2,NOW() FROM webhook_subscriptions WHERE company_id=$3 AND event_type=$4 AND active ON CONFLICT(subscription_id,event_id) DO NOTHING`, eventID, body, companyID, eventType)
	return err
}

// webhookTimeout is how long an address may take to answer.
const webhookTimeout = 10 * time.Second

// WebhookClient sends webhooks. Their addresses are entered by users of the API.
func WebhookClient() *http.Client { return shared.PublicHTTPClient(webhookTimeout) }

type delivery struct {
	id               int64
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
	for count := range limit {
		var d delivery
		// Leased while it is sent: longer than an address may take to answer.
		err := h.pool.QueryRow(ctx, `UPDATE webhook_deliveries d SET next_attempt_at=NOW()+INTERVAL '5 minutes'
			FROM webhook_subscriptions s
			WHERE s.id=d.subscription_id AND d.id=(
				SELECT id FROM webhook_deliveries
				WHERE delivered_at IS NULL AND dead_lettered_at IS NULL AND COALESCE(next_attempt_at,NOW())<=NOW()
				ORDER BY next_attempt_at NULLS FIRST, id LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING d.id,d.event_id,d.payload,s.endpoint,s.secret_ciphertext,d.attempt_count`).Scan(&d.id, &d.eventID, &d.payload, &d.endpoint, &d.secret, &d.attempts)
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
	secret, err := h.decryptSecret(d.secret)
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
