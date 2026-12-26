-- People see what a connection does and restart what has stopped. Locks: ACCESS EXCLUSIVE for a moment on three tables, whose
-- rows are not rewritten; the indexes are built while writers of these tables wait.
ALTER TABLE connector_connections ADD COLUMN checked_at TIMESTAMPTZ, ADD COLUMN failing_since TIMESTAMPTZ, ADD COLUMN told_at TIMESTAMPTZ;
-- uncertain: an attempt has ended without a clear answer, so the provider may have done it.
ALTER TABLE connector_outbox_commands ADD COLUMN last_error TEXT, ADD COLUMN answer JSONB, ADD COLUMN uncertain BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE connector_outbox_commands SET uncertain = TRUE WHERE attempts > 0 AND state <> 'completed';
-- What has stopped before is told once, together. Some of it stopped only because no module takes it: the first need
-- nobody, the others wait for modules to come.
ALTER TABLE outbox_events ADD COLUMN alerted_at TIMESTAMPTZ;
UPDATE outbox_events SET published_at = NOW() WHERE published_at IS NULL AND event_type IN ('fixed_assets.asset.disposed', 'messaging.sent', 'messaging.delivered', 'messaging.read', 'messaging.unknown');
UPDATE outbox_events SET publish_attempts = 0, next_attempt_at = NOW() WHERE published_at IS NULL AND event_type IN ('messaging.failed', 'shipment.status_updated');

CREATE INDEX idx_connector_outbox_connection ON connector_outbox_commands (connection_id, id DESC);
CREATE INDEX idx_connector_outbox_dead ON connector_outbox_commands (id) WHERE state = 'dead_letter';
CREATE INDEX idx_connector_outbox_exhausted ON connector_outbox_commands (next_attempt) WHERE state IN ('pending', 'processing') AND attempts >= 5;
CREATE INDEX idx_connector_inbox_connection ON connector_inbox_events (connection_id, id DESC);

-- Whom a notice has reached, so that nobody gets it again because it could not reach somebody else.
CREATE TABLE notices_told (
	recipient_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	type TEXT NOT NULL,
	dedupe_key TEXT NOT NULL,
	told_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (recipient_id, type, dedupe_key)
);
CREATE INDEX idx_notices_told_at ON notices_told (told_at);
