-- name: CreateBankConnection :one
INSERT INTO bank_connections (
    company_id, provider_id, connection_ref, status, consent_expires_at, health_status
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING *;

-- name: GetBankConnection :one
SELECT * FROM bank_connections WHERE id = $1 AND company_id = $2;

-- name: CompanyOfBankConnection :one
-- Nothing but the company, for what knows a connection by its id alone: the webhook of a
-- provider, whose signature is checked next, the event that it leaves behind, and the tasks
-- that an earlier release has queued.
SELECT c.id FROM companies c JOIN bank_connections b ON b.company_id = c.id WHERE b.id = @connection_id;

-- name: ListBankConnections :many
SELECT * FROM bank_connections WHERE company_id = $1 ORDER BY created_at DESC;

-- name: UpdateBankConnectionStatus :execrows
UPDATE bank_connections SET status = $2, health_status = $3, error_details = $4, updated_at = NOW() WHERE id = $1 AND company_id = $5;

-- name: CreateBankConnectionAccount :one
INSERT INTO bank_connection_accounts (
    connection_id, bank_account_id, external_account_id
) VALUES (
    $1, $2, $3
) RETURNING *;

-- name: GetBankConnectionAccount :one
SELECT * FROM bank_connection_accounts WHERE connection_id = $1 AND external_account_id = $2;

-- name: ListBankConnectionAccounts :many
SELECT * FROM bank_connection_accounts WHERE connection_id = $1;

-- name: UpdateBankConnectionAccountCursor :exec
UPDATE bank_connection_accounts SET cursor = $2, last_synced_at = NOW(), updated_at = NOW() WHERE id = $1;

-- name: CreateBankFeedSyncRun :one
INSERT INTO bank_feed_sync_runs (
    connection_id, status
) VALUES (
    $1, $2
) RETURNING *;

-- name: UpdateBankFeedSyncRun :exec
UPDATE bank_feed_sync_runs SET status = $2, completed_at = $3, error_details = $4 WHERE id = $1;

-- name: ListDueBankFeedConnections :many
-- The scheduler runs at a fixed cadence, while each company controls its own
-- sync interval. A failed run is eligible for recovery on the next scan;
-- an abandoned PENDING run is recoverable after the same 15-minute lease
-- window used by the connection sync task. Consent and status are checked in
-- SQL so a queued scanner task cannot broaden into disconnected or expired
-- connections.
WITH latest AS (
    SELECT DISTINCT ON (connection_id)
           connection_id, status, started_at, completed_at
    FROM bank_feed_sync_runs
    ORDER BY connection_id, started_at DESC, id DESC
)
SELECT bc.id, bc.company_id
FROM bank_connections bc
JOIN finance_automation_settings fas ON fas.company_id = bc.company_id
LEFT JOIN latest ON latest.connection_id = bc.id
WHERE fas.bank_feed_auto_sync_enabled
  AND bc.status = 'ACTIVE'
  AND (bc.consent_expires_at IS NULL OR bc.consent_expires_at > NOW())
  AND (
      latest.connection_id IS NULL
      OR latest.status = 'FAILED'
      OR (
          latest.status = 'PENDING'
          AND latest.started_at <= NOW() - INTERVAL '15 minutes'
      )
      OR (
          latest.status = 'COMPLETED'
          AND COALESCE(latest.completed_at, latest.started_at) <= NOW() -
              (fas.bank_feed_sync_interval_minutes * INTERVAL '1 minute')
      )
  )
ORDER BY bc.company_id, bc.id;

-- name: CreateBankFeedEvent :one
INSERT INTO bank_feed_events (
    connection_id, provider_id, event_type, payload, payload_hash, occurred_at
) VALUES (
    $1, $2, $3, $4, $5, $6
)
ON CONFLICT (connection_id, payload_hash) WHERE payload_hash <> ''
DO UPDATE SET updated_at = bank_feed_events.updated_at
RETURNING *;

-- name: CompanyOfBankFeedEvent :one
-- Nothing but the company, for a task that an earlier release has queued without it.
SELECT c.id FROM companies c JOIN bank_connections b ON b.company_id = c.id JOIN bank_feed_events e ON e.connection_id = b.id WHERE e.id = @id;

-- name: GetBankFeedEvent :one
SELECT e.* FROM bank_feed_events e JOIN bank_connections b ON b.id = e.connection_id WHERE e.id = @id AND b.company_id = @company_id;

-- name: ClaimBankFeedEvent :execrows
UPDATE bank_feed_events e
SET status = 'PROCESSING', updated_at = NOW()
FROM bank_connections b
WHERE e.id = @id AND b.id = e.connection_id AND b.company_id = @company_id
  AND (
      e.status IN ('PENDING', 'FAILED')
      OR (e.status = 'PROCESSING' AND e.updated_at < NOW() - INTERVAL '15 minutes')
  );

-- name: UpdateBankFeedEventStatus :execrows
UPDATE bank_feed_events e SET status = @status, error_details = sqlc.narg(error_details), updated_at = NOW()
FROM bank_connections b WHERE e.id = @id AND b.id = e.connection_id AND b.company_id = @company_id;
