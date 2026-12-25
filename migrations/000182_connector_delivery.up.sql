-- Events that failed wait before they are tried again, and one that is being handled is
-- leased. Locks: ACCESS EXCLUSIVE for a moment on four tables, whose rows are not rewritten;
-- the index is built while writers of outbox_events wait.
ALTER TABLE outbox_events ADD COLUMN next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
CREATE INDEX idx_outbox_events_due ON outbox_events(next_attempt_at, id) WHERE published_at IS NULL AND publish_attempts < 10;

ALTER TABLE webhook_deliveries ADD COLUMN last_error TEXT;

-- An encrypted secret of a provider with several keys does not fit into 255 characters.
ALTER TABLE connector_connections ALTER COLUMN secret_ref TYPE TEXT;

-- What the provider calls the payment. Refunds and lookups of some name nothing else.
ALTER TABLE payment_intents ADD COLUMN provider_object_id TEXT;
CREATE INDEX idx_payment_intents_object ON payment_intents(connection_id, provider_object_id) WHERE provider_object_id IS NOT NULL;
CREATE INDEX idx_payment_intents_source ON payment_intents(source_type, source_id);
