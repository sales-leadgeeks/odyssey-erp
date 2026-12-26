DROP INDEX idx_bank_feed_sync_runs_connection;
ALTER TABLE bank_feed_sync_runs DROP COLUMN new_rows;
DROP INDEX bank_connection_accounts_bank_account_key;
ALTER TABLE bank_connection_accounts DROP COLUMN starts_on;
