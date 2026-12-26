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
SELECT * FROM bank_connection_accounts WHERE connection_id = $1 ORDER BY id;

-- name: UpdateBankConnectionAccountCursor :exec
UPDATE bank_connection_accounts SET cursor = $2, last_synced_at = NOW(), updated_at = NOW() WHERE id = $1;

-- name: CreateBankFeedSyncRun :one
INSERT INTO bank_feed_sync_runs (
    connection_id, status
) VALUES (
    $1, $2
) RETURNING *;

-- name: UpdateBankFeedSyncRun :exec
UPDATE bank_feed_sync_runs SET status = $2, completed_at = $3, error_details = $4, new_rows = $5 WHERE id = $1;

-- name: ListDueBankFeedConnections :many
-- The scheduler runs at a fixed cadence, while each company controls its own
-- sync interval. A failed run is repeated after an hour, so that a bank does not
-- lock keys that it refuses;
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
  AND EXISTS (SELECT 1 FROM bank_connection_accounts a WHERE a.connection_id = bc.id)
  AND NOT EXISTS (SELECT 1 FROM connector_connections k WHERE k.id::text = bc.connection_ref AND k.company_id = bc.company_id AND k.status = 'disabled')
  AND (
      latest.connection_id IS NULL
      OR (
          latest.status = 'FAILED'
          AND COALESCE(latest.completed_at, latest.started_at) <= NOW() - INTERVAL '1 hour'
      )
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

-- name: BankFeedAccounts :many
-- The bank accounts of a company that are fetched from their bank.
SELECT a.id, a.connection_id, a.bank_account_id, b.name, b.currency, a.external_account_id, a.starts_on, COALESCE(a.cursor, '')::text AS until, a.last_synced_at,
    COALESCE(k.name, c.provider_id)::text AS connection, COALESCE(k.status = 'disabled', TRUE)::boolean AS disabled
FROM bank_connection_accounts a
JOIN bank_connections c ON c.id = a.connection_id
JOIN bank_accounts b ON b.id = a.bank_account_id AND b.company_id = c.company_id
LEFT JOIN connector_connections k ON k.id::text = c.connection_ref AND k.company_id = c.company_id AND k.provider = c.provider_id
WHERE c.company_id = @company_id::bigint
ORDER BY connection, a.connection_id, b.name, a.id;

-- name: BankFeedRuns :many
SELECT r.id, r.status, r.started_at, r.completed_at, COALESCE(r.error_details, '')::text AS problem, r.new_rows, COALESCE(k.name, c.provider_id)::text AS connection,
    (r.status = 'PENDING' AND r.started_at < NOW() - INTERVAL '15 minutes')::boolean AS broken_off
FROM bank_feed_sync_runs r
JOIN bank_connections c ON c.id = r.connection_id
LEFT JOIN connector_connections k ON k.id::text = c.connection_ref AND k.company_id = c.company_id AND k.provider = c.provider_id
WHERE c.company_id = @company_id::bigint
ORDER BY r.id DESC LIMIT 20;

-- name: BankFeedConnections :many
-- The connections to banks that people have made on the settings page.
SELECT id, name FROM connector_connections
WHERE company_id = @company_id::bigint AND provider = ANY(@providers::text[]) AND status <> 'disabled'
ORDER BY name, id;

-- name: BankAccountsWithoutFeed :many
SELECT b.id, b.name, b.account_number, b.currency FROM bank_accounts b
WHERE b.company_id = @company_id::bigint AND b.is_active AND NOT EXISTS (SELECT 1 FROM bank_connection_accounts a WHERE a.bank_account_id = b.id)
ORDER BY b.name, b.id;

-- name: FetchesBankFeeds :one
SELECT COALESCE((SELECT bank_feed_auto_sync_enabled FROM finance_automation_settings WHERE company_id = @company_id::bigint), FALSE)::boolean;

-- name: OpenBankFeed :one
INSERT INTO bank_connections (company_id, provider_id, connection_ref)
SELECT k.company_id, k.provider, k.id::text FROM connector_connections k
WHERE k.id = @connection_id::bigint AND k.company_id = @company_id::bigint AND k.provider = ANY(@providers::text[]) AND k.status <> 'disabled'
ON CONFLICT (company_id, provider_id, connection_ref) DO UPDATE SET updated_at = NOW()
RETURNING id;

-- name: BankAccountToFeed :one
SELECT account_number FROM bank_accounts WHERE id = $1 AND company_id = $2 AND is_active FOR SHARE;

-- name: LastDayOfFiles :one
-- The last day for which a bank account has rows of a file. The bank may name them otherwise than the file.
SELECT COALESCE(MAX(t.date), '-infinity')::date FROM bank_transactions t JOIN statement_import_runs r ON r.id = t.import_run_id
WHERE t.bank_account_id = $1 AND r.company_id = $2 AND r.filename NOT LIKE 'feed\_sync\_run\_%';

-- name: AddBankFeedAccount :one
INSERT INTO bank_connection_accounts (connection_id, bank_account_id, external_account_id, starts_on)
VALUES (@connection_id, @bank_account_id, @external_account_id, @starts_on::date) RETURNING id;

-- name: RemoveBankFeedAccount :one
DELETE FROM bank_connection_accounts a USING bank_connections c
WHERE a.id = $1 AND c.id = a.connection_id AND c.company_id = $2 RETURNING a.bank_account_id;

-- name: ConnectionOfBankFeed :one
SELECT k.id FROM bank_connections c JOIN connector_connections k ON k.id::text = c.connection_ref AND k.company_id = c.company_id AND k.provider = c.provider_id
WHERE c.id = $1 AND c.company_id = $2;
