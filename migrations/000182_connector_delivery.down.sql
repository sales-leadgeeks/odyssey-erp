-- Fails if a secret is longer than the earlier release can store; such a connection has to
-- be deleted first.
ALTER TABLE connector_connections ALTER COLUMN secret_ref TYPE VARCHAR(255);
DROP INDEX idx_payment_intents_source;
ALTER TABLE payment_intents DROP COLUMN provider_object_id;
ALTER TABLE webhook_deliveries DROP COLUMN last_error;
DROP INDEX idx_outbox_events_due;
ALTER TABLE outbox_events DROP COLUMN next_attempt_at;
