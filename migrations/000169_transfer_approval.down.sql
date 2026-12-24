SET lock_timeout = '5s';
ALTER TABLE transfer_orders DROP COLUMN approved_at, DROP COLUMN approved_by;
RESET lock_timeout;
