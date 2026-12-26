DROP TABLE notices_told;
DROP INDEX idx_connector_inbox_connection;
DROP INDEX idx_connector_outbox_exhausted;
DROP INDEX idx_connector_outbox_dead;
DROP INDEX idx_connector_outbox_connection;
ALTER TABLE outbox_events DROP COLUMN alerted_at;
ALTER TABLE connector_outbox_commands DROP COLUMN uncertain, DROP COLUMN answer, DROP COLUMN last_error;
ALTER TABLE connector_connections DROP COLUMN told_at, DROP COLUMN failing_since, DROP COLUMN checked_at;
