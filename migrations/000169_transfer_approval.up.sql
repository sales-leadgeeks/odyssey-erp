-- Who approved a transfer between warehouses, which is never who created it.
--
-- Read-only check: transfers that were approved before, by nobody knows whom:
--   SELECT company_id, transfer_number, status FROM transfer_orders WHERE status <> 'DRAFT' AND status <> 'CANCELLED' AND approved_by IS NULL ORDER BY 1, 2;
--
-- Locks: transfer_orders for a moment. After 5 seconds of waiting the migration gives
-- up and has changed nothing; run "migrate force 168" and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE transfer_orders
    ADD COLUMN approved_by BIGINT REFERENCES users (id),
    ADD COLUMN approved_at TIMESTAMPTZ,
    ADD CONSTRAINT transfer_orders_other_approver CHECK (approved_by IS NULL OR approved_by <> created_by);
RESET lock_timeout;
