-- 000144 down: drop the indexes, checks and columns 000144 added.
-- The data fixes are NOT reverted: holds moved from OPEN to ACTIVE and
-- modules moved from MRP to WORK_ORDER keep their new values (the old
-- values were never enforced by anything, and the Go code writes the new
-- ones). product_id, warehouse_id and lot_id are lost with their columns.

DROP INDEX IF EXISTS idx_qms_holds_active_product;
DROP INDEX IF EXISTS idx_qms_holds_active_ref;

ALTER TABLE qms_holds
    DROP CONSTRAINT IF EXISTS chk_qms_holds_product_has_product_id,
    DROP CONSTRAINT IF EXISTS chk_qms_holds_status;

ALTER TABLE qms_holds
    DROP COLUMN IF EXISTS lot_id,
    DROP COLUMN IF EXISTS warehouse_id,
    DROP COLUMN IF EXISTS product_id;
