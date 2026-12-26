-- A spare part that is linked to a product and a warehouse leaves the stock when it is issued to a work order, and can
-- come back. movement is the code of the movement with which it left, and product_id and warehouse_id say from where;
-- they are empty for a part without stock, and for everything that was issued before this release, which moved nothing:
-- when that comes back, no stock moves either.
--
-- Quantities and costs were floating-point numbers. They keep their value (15 digits). unit_cost is what somebody typed
-- until a part leaves the stock, and then what the stock says; total_cost is the cost of what has not come back.
--
-- Locks work_order_spare_parts while it is rewritten.
ALTER TABLE work_order_spare_parts DROP CONSTRAINT IF EXISTS finite_numbers;
ALTER TABLE work_order_spare_parts
    ALTER COLUMN quantity TYPE NUMERIC,
    ALTER COLUMN unit_cost TYPE NUMERIC,
    ALTER COLUMN total_cost TYPE NUMERIC,
    ADD COLUMN returned_quantity NUMERIC NOT NULL DEFAULT 0,
    ADD COLUMN product_id BIGINT REFERENCES products (id),
    ADD COLUMN warehouse_id BIGINT REFERENCES warehouses (id),
    ADD COLUMN movement TEXT,
    ADD CONSTRAINT work_order_spare_parts_returned_check CHECK (returned_quantity = 0 OR returned_quantity > 0 AND returned_quantity <= quantity AND issued_at IS NOT NULL),
    ADD CONSTRAINT work_order_spare_parts_stock_check CHECK ((product_id IS NULL) = (warehouse_id IS NULL) AND (product_id IS NULL) = (movement IS NULL) AND (product_id IS NULL OR issued_at IS NOT NULL));
SELECT keep_numbers_finite('work_order_spare_parts');
