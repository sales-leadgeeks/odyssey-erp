-- 000146 down: drop the index and the two bridge columns 000146 added.
-- spare_parts.product_id / warehouse_id values are lost with the columns;
-- the foreign keys go with them.

DROP INDEX IF EXISTS idx_spare_parts_product;

ALTER TABLE spare_parts
    DROP COLUMN IF EXISTS warehouse_id,
    DROP COLUMN IF EXISTS product_id;
