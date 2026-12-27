-- name: ConnectionCommands :many
-- What was sent to a provider, with what has stopped first.
SELECT o.id, o.command_type, o.correlation_id, o.state, o.attempts, o.created_at, o.updated_at, COALESCE(o.last_error, '')::text AS problem, CASE WHEN o.command_type = 'messaging.send' THEN '' ELSE COALESCE(o.answer::text, '') END::text AS answer,
	(o.command_type <> 'payment.refund' OR EXISTS (SELECT 1 FROM payment_refunds r JOIN payment_intents i ON i.id = r.payment_intent_id
		WHERE i.company_id = o.company_id AND i.connection_id = o.connection_id AND r.provider_reference = o.payload->>'refund_key' AND r.status IN ('PENDING', 'PROCESSING')))::boolean AS repeatable
FROM connector_outbox_commands o
WHERE o.connection_id = @connection_id AND o.company_id = @company_id
ORDER BY o.state <> 'dead_letter', o.id DESC LIMIT 100;

-- name: ConnectionNotices :many
SELECT id, provider_event_id, processed, created_at, processed_at FROM connector_inbox_events
WHERE connection_id = @connection_id AND company_id = @company_id
ORDER BY id DESC LIMIT 50;

-- name: ConnectionMappings :many
SELECT m.id, m.local_entity_type, m.remote_entity_type, m.remote_entity_id, m.created_at,
	COALESCE(c.code, p.sku, w.code, o.doc_number, m.local_entity_id::text)::text AS code, COALESCE(c.name, p.name, w.name, '')::text AS name
FROM connector_object_mappings m
LEFT JOIN customers c ON m.local_entity_type = 'customer' AND c.id = m.local_entity_id
LEFT JOIN products p ON m.local_entity_type = 'product' AND p.id = m.local_entity_id
LEFT JOIN warehouses w ON m.local_entity_type = 'warehouse' AND w.id = m.local_entity_id
LEFT JOIN sales_orders o ON m.local_entity_type = 'sales_order' AND o.id = m.local_entity_id
WHERE m.connection_id = @connection_id AND m.company_id = @company_id
	AND (@search::text = '' OR m.remote_entity_id = @search OR LOWER(COALESCE(c.code, p.sku, w.code, o.doc_number)) = LOWER(@search))
ORDER BY m.local_entity_type = 'sales_order', m.id DESC LIMIT 200;

-- name: RecordToMap :one
-- Records are named by their code. One without a company belongs to all.
SELECT id FROM (
	SELECT c.id, c.company_id FROM customers c WHERE @kind::text = 'customer' AND c.code = @code::text AND c.company_id = @company_id::bigint AND c.is_active
	UNION ALL
	SELECT p.id, p.company_id FROM products p WHERE @kind = 'product' AND p.sku = @code AND (p.company_id = @company_id OR p.company_id IS NULL) AND p.is_active
	UNION ALL
	SELECT w.id, b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE @kind = 'warehouse' AND w.code = @code AND b.company_id = @company_id
) r ORDER BY company_id NULLS LAST LIMIT 1;

-- name: MapRecord :one
INSERT INTO connector_object_mappings (company_id, connection_id, local_entity_type, local_entity_id, remote_entity_type, remote_entity_id)
SELECT c.company_id, c.id, @kind, @record_id, @kind, @remote_id FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
RETURNING id;

-- name: UnmapRecord :one
-- The orders that have come keep theirs, so that none comes twice.
DELETE FROM connector_object_mappings WHERE id = @id AND connection_id = @connection_id AND company_id = @company_id AND local_entity_type <> 'sales_order'
RETURNING local_entity_type, local_entity_id, remote_entity_id;

-- name: SendCommandAgain :one
-- A refund that the provider refused is no longer kept free, and another one may have been made since. One of which nobody
-- knows whether it was made still is: with the same key it is made once.
WITH sent AS (
	UPDATE connector_outbox_commands o SET state = 'pending', attempts = 0, next_attempt = NOW(), updated_at = NOW()
	WHERE o.id = @id AND o.connection_id = @connection_id AND o.company_id = @company_id AND o.state = 'dead_letter'
		AND (o.command_type <> 'payment.refund' OR EXISTS (SELECT 1 FROM payment_refunds r JOIN payment_intents i ON i.id = r.payment_intent_id
			WHERE i.company_id = o.company_id AND i.connection_id = o.connection_id AND r.provider_reference = o.payload->>'refund_key' AND r.status IN ('PENDING', 'PROCESSING')))
	RETURNING o.id, o.command_type, o.correlation_id
), letter AS (
	UPDATE connector_dead_letter_events d SET replayed_at = NOW(), updated_at = NOW() FROM sent WHERE d.command_id = sent.id AND d.replayed_at IS NULL
)
SELECT command_type, correlation_id FROM sent;

-- name: GiveUpCommand :one
WITH closed AS (
	UPDATE connector_outbox_commands o SET state = 'failed', updated_at = NOW()
	WHERE o.id = @id AND o.connection_id = @connection_id AND o.company_id = @company_id AND o.state = 'dead_letter'
	RETURNING o.id, o.command_type, o.correlation_id, COALESCE(o.payload->>'refund_key', '')::text AS refund_key
), letter AS (
	UPDATE connector_dead_letter_events d SET replayed_at = NOW(), updated_at = NOW() FROM closed WHERE d.command_id = closed.id AND d.replayed_at IS NULL
)
SELECT command_type, correlation_id, refund_key FROM closed;

-- name: BuryLostCommands :many
-- Commands of which nobody was told: the program stopped during the last attempt, or before it wrote down how that ended.
WITH lost AS (
	UPDATE connector_outbox_commands SET state = 'dead_letter', updated_at = NOW(), last_error = COALESCE(last_error, @problem::text), uncertain = TRUE
	WHERE state IN ('pending', 'processing') AND attempts >= 5 AND next_attempt <= NOW()
	RETURNING id
), letters AS (
INSERT INTO connector_dead_letter_events (command_id, company_id, connection_id, command_type, correlation_id, attempts, error_message)
SELECT o.id, o.company_id, o.connection_id, o.command_type, o.correlation_id, o.attempts, COALESCE(o.last_error, @problem::text)
FROM connector_outbox_commands o
WHERE o.id IN (
	SELECT id FROM lost
	UNION ALL
	SELECT q.id FROM connector_outbox_commands q WHERE q.state = 'dead_letter' AND NOT EXISTS (SELECT 1 FROM connector_dead_letter_events d WHERE d.command_id = q.id AND d.replayed_at IS NULL)
)
ON CONFLICT (command_id) DO UPDATE SET attempts = EXCLUDED.attempts, error_message = EXCLUDED.error_message, dead_lettered_at = NOW(), alerted_at = NULL, replayed_at = NULL, updated_at = NOW()
RETURNING command_id
)
SELECT o.* FROM connector_outbox_commands o JOIN letters l ON l.command_id = o.id;

-- name: ReplaceConnectionSecret :one
UPDATE connector_connections SET secret_ref = @secret_ref, updated_at = NOW() WHERE id = @id AND company_id = @company_id RETURNING *;

-- name: ConnectionsToCheck :many
-- Every hour, again soon after the first failure, and more often while it does not work.
SELECT * FROM connector_connections
WHERE status <> 'disabled' AND (checked_at IS NULL OR checked_at < NOW() - INTERVAL '1 hour' OR status = 'healthy' AND failing_since IS NOT NULL AND checked_at < NOW() - INTERVAL '4 minutes' OR status <> 'healthy' AND checked_at < NOW() - INTERVAL '10 minutes')
ORDER BY checked_at NULLS FIRST, id LIMIT 50;

-- name: NoteConnectionCheck :one
-- One failure is not the end of a connection: new batches are only paid through one that is healthy. When somebody asks, the
-- answer counts at once. It counts for the secret with which the provider was asked, and as long as nobody has switched
-- the connection off.
UPDATE connector_connections SET checked_at = NOW(), last_error = NULLIF(@problem::text, ''),
	status = CASE WHEN @problem = '' THEN 'healthy' WHEN failing_since IS NOT NULL OR @at_once::boolean THEN @status::text ELSE status END,
	failing_since = CASE WHEN @problem <> '' THEN COALESCE(failing_since, NOW()) END
WHERE id = @id AND company_id = @company_id AND status <> 'disabled' AND secret_ref = @secret_ref
RETURNING *;

-- name: PostponeConnectionCheck :exec
UPDATE connector_connections SET checked_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: ConnectionsToTellAbout :many
-- Whoever has just seen that it fails has a few minutes to put it right.
SELECT * FROM connector_connections WHERE status NOT IN ('healthy', 'disabled') AND failing_since < NOW() - INTERVAL '4 minutes' AND (told_at IS NULL OR told_at < failing_since) ORDER BY id LIMIT 200;

-- name: ConnectionTold :exec
UPDATE connector_connections SET told_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: ParkedEvents :many
-- News between modules that could not be handled. Those of payments have a page of their own.
SELECT id, event_type, aggregate_type, aggregate_id, created_at, COALESCE(last_error, '')::text AS problem FROM outbox_events
WHERE company_id = $1 AND published_at IS NULL AND publish_attempts >= 10 AND next_attempt_at <= NOW()
	AND NOT (aggregate_type = 'PaymentIntent' AND event_type LIKE 'payment.%')
ORDER BY id LIMIT 200;

-- name: HandleEventAgain :one
UPDATE outbox_events SET publish_attempts = 0, next_attempt_at = NOW(), alerted_at = NULL
WHERE id = @id AND company_id = @company_id AND published_at IS NULL AND publish_attempts >= 10 AND next_attempt_at <= NOW()
	AND NOT (aggregate_type = 'PaymentIntent' AND event_type LIKE 'payment.%')
RETURNING event_type, aggregate_type, aggregate_id;

-- name: LeaveEvent :one
-- It counts as delivered and keeps its error.
UPDATE outbox_events SET published_at = NOW()
WHERE id = @id AND company_id = @company_id AND published_at IS NULL AND publish_attempts >= 10 AND next_attempt_at <= NOW()
	AND NOT (aggregate_type = 'PaymentIntent' AND event_type LIKE 'payment.%')
RETURNING event_type, aggregate_type, aggregate_id;

-- name: ParkedEventsToTell :many
SELECT company_id, ARRAY_AGG(id ORDER BY id)::bigint[] AS ids, MIN(event_type)::text AS event_type FROM outbox_events
WHERE published_at IS NULL AND publish_attempts >= 10 AND next_attempt_at <= NOW() AND alerted_at IS NULL
	AND NOT (aggregate_type = 'PaymentIntent' AND event_type LIKE 'payment.%')
GROUP BY company_id;

-- name: ParkedEventsTold :exec
UPDATE outbox_events SET alerted_at = NOW()
WHERE company_id = @company_id AND id = ANY (@ids::bigint[]) AND published_at IS NULL AND publish_attempts >= 10;
