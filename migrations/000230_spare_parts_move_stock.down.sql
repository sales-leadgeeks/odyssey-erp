-- The movements and their journals stay. What has come back would be lost, so quantity becomes what was used; a part of
-- which everything came back is as if it had not been issued.
ALTER TABLE work_order_spare_parts DROP CONSTRAINT work_order_spare_parts_returned_check, DROP CONSTRAINT work_order_spare_parts_stock_check, DROP CONSTRAINT IF EXISTS finite_numbers;
UPDATE work_order_spare_parts SET issued_at = NULL, issued_by = NULL WHERE returned_quantity > 0 AND returned_quantity = quantity;
UPDATE work_order_spare_parts SET quantity = quantity - returned_quantity WHERE returned_quantity > 0 AND returned_quantity < quantity;
ALTER TABLE work_order_spare_parts
    DROP COLUMN returned_quantity,
    DROP COLUMN product_id,
    DROP COLUMN warehouse_id,
    ALTER COLUMN quantity TYPE DOUBLE PRECISION,
    ALTER COLUMN unit_cost TYPE DOUBLE PRECISION,
    ALTER COLUMN total_cost TYPE DOUBLE PRECISION;
SELECT keep_numbers_finite('work_order_spare_parts');
