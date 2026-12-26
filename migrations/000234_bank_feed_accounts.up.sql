-- Which bank accounts are fetched from their bank, since when, and what each time brought. A bank account has one
-- source, or its money would come twice. No release before had a bank to connect, so there should be no rows; this finds
-- accounts that would be in the way:
--   SELECT bank_account_id, COUNT(*) FROM bank_connection_accounts GROUP BY 1 HAVING COUNT(*) > 1;
ALTER TABLE bank_connection_accounts ADD COLUMN starts_on DATE;
UPDATE bank_connection_accounts SET starts_on = CASE WHEN cursor ~ '^\d{4}-\d{2}-\d{2}$' THEN cursor::date ELSE created_at::date END;
ALTER TABLE bank_connection_accounts ALTER COLUMN starts_on SET NOT NULL;
CREATE UNIQUE INDEX bank_connection_accounts_bank_account_key ON bank_connection_accounts (bank_account_id);
ALTER TABLE bank_feed_sync_runs ADD COLUMN new_rows INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_bank_feed_sync_runs_connection ON bank_feed_sync_runs (connection_id, id DESC);
