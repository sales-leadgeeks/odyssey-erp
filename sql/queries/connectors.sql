-- name: CreateConnection :one
INSERT INTO connector_connections (
    company_id, provider, type, name, secret_ref, status, token_expiry
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
) RETURNING *;

-- name: GetConnection :one
SELECT * FROM connector_connections
WHERE id = $1 AND company_id = $2;

-- name: ListConnections :many
SELECT * FROM connector_connections
WHERE company_id = $1
ORDER BY created_at DESC;

-- name: UpdateConnectionStatus :one
UPDATE connector_connections
SET status = @status::text, last_error = sqlc.narg(last_error)::text, updated_at = NOW(),
	checked_at = CASE WHEN @status::text = 'disabled' THEN checked_at ELSE NOW() END,
	failing_since = CASE WHEN @status::text <> 'disabled' AND sqlc.narg(last_error)::text IS NOT NULL THEN COALESCE(failing_since, NOW()) END
WHERE id = @id AND company_id = @company_id
RETURNING *;

-- name: EnqueueOutboxCommand :one
INSERT INTO connector_outbox_commands (
    company_id, connection_id, command_type, correlation_id, payload
) VALUES (
    $1, $2, $3, $4, $5
) RETURNING *;

-- name: GetPendingOutboxCommands :many
-- Those of a disabled connection wait until it is enabled.
SELECT * FROM connector_outbox_commands o
WHERE state IN ('pending', 'processing')
  AND next_attempt <= NOW()
  AND EXISTS (SELECT 1 FROM connector_connections c WHERE c.id = o.connection_id AND c.status <> 'disabled')
ORDER BY next_attempt ASC
LIMIT $1;

-- name: ClaimOutboxCommand :one
-- Claims one command for execution: CAS on state/next_attempt/attempts, bumps
-- attempts and leases the row for 10 minutes so an overlapping sweep skips it.
UPDATE connector_outbox_commands o
SET uncertain = uncertain OR state = 'processing', -- the worker stopped during the attempt before
    state = 'processing',
    attempts = attempts + 1,
    next_attempt = NOW() + INTERVAL '10 minutes',
    updated_at = NOW()
WHERE o.id = $1 AND o.company_id = $2
  AND state IN ('pending', 'processing')
  AND next_attempt <= NOW()
  AND attempts < 5
  AND EXISTS (SELECT 1 FROM connector_connections c WHERE c.id = o.connection_id AND c.status <> 'disabled')
RETURNING *;

-- name: UpdateOutboxCommandState :one
UPDATE connector_outbox_commands
SET state = @state,
    next_attempt = @next_attempt,
    last_error = sqlc.narg(problem),
    answer = sqlc.narg(answer),
    uncertain = uncertain OR @unclear::boolean,
    updated_at = NOW()
WHERE id = @id AND company_id = @company_id
RETURNING *;

-- name: InsertInboxEvent :one
INSERT INTO connector_inbox_events (
    company_id, connection_id, provider_event_id, raw_payload
) VALUES (
    $1, $2, $3, $4
) ON CONFLICT (connection_id, provider_event_id) DO UPDATE
SET provider_event_id = connector_inbox_events.provider_event_id
RETURNING *;

-- name: GetUnprocessedInboxEvents :many
SELECT * FROM connector_inbox_events
WHERE company_id = $1 AND connection_id = $2 AND processed = false
ORDER BY created_at ASC
LIMIT $3;

-- name: InsertCanonicalEvent :one
INSERT INTO connector_canonical_events (
    company_id, connection_id, event_type, event_time, correlation_id, causation_id, payload
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
) RETURNING *;

-- name: CreateObjectMapping :one
INSERT INTO connector_object_mappings (
    company_id, connection_id, local_entity_type, local_entity_id, remote_entity_type, remote_entity_id
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING *;

-- name: GetObjectMappingByLocal :one
SELECT * FROM connector_object_mappings
WHERE company_id = $1 AND connection_id = $2 AND local_entity_type = $3 AND local_entity_id = $4;

-- name: GetObjectMappingByRemote :one
SELECT * FROM connector_object_mappings
WHERE company_id = $1 AND connection_id = $2 AND remote_entity_type = $3 AND remote_entity_id = $4;

-- name: CreateSyncRun :one
INSERT INTO connector_sync_runs (
    company_id, connection_id, sync_type, status, cursor_value
) VALUES (
    $1, $2, $3, $4, $5
) RETURNING *;
