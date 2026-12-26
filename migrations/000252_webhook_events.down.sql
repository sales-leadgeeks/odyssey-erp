-- The earlier release cannot open secrets that begin with vault:, and would try them for ever. They are paused, and need a
-- subscription with a new secret there.
UPDATE webhook_subscriptions SET active = FALSE WHERE secret_ciphertext LIKE 'vault:%';
ALTER TABLE api_keys DROP COLUMN parent_id, DROP COLUMN last_used_at;
ALTER TABLE webhook_subscriptions DROP COLUMN failing_since, DROP COLUMN quiet_until, DROP COLUMN failures;
DROP INDEX idx_webhook_deliveries_waiting;
ALTER TABLE webhook_deliveries ALTER COLUMN next_attempt_at DROP NOT NULL, ALTER COLUMN next_attempt_at DROP DEFAULT;
DROP INDEX idx_webhook_deliveries_given_up;
DROP INDEX idx_webhook_deliveries_delivered;
DROP INDEX idx_webhook_deliveries_subscription;
DROP INDEX idx_webhook_subscriptions_active;
ALTER TABLE webhook_subscriptions ALTER COLUMN secret_hash DROP DEFAULT;
DROP TRIGGER announce ON projects;
DROP TRIGGER announce ON suppliers;
DROP TRIGGER announce ON customers;
DROP TRIGGER announce ON products;
DROP TRIGGER announce ON ap_payments;
DROP TRIGGER announce ON ap_invoices;
DROP TRIGGER announce ON grns;
DROP TRIGGER announce ON pos;
DROP TRIGGER announce ON ar_payments;
DROP TRIGGER announce ON ar_credit_notes;
DROP TRIGGER announce ON ar_invoices;
DROP TRIGGER announce ON delivery_orders;
DROP TRIGGER announce ON sales_orders;
DROP FUNCTION announce_event();
