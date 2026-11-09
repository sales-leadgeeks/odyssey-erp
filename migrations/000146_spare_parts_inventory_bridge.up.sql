-- 000146: spare_parts.product_id and spare_parts.warehouse_id bridge columns
-- (Batch C, C2).
--
-- Both columns are nullable links from a CMMS spare part to the inventory
-- product it corresponds to and the warehouse it is normally kept in. They
-- are catalogue links only: no stock movement is posted for spare-part
-- usage (design C2). Company ownership is enforced by the application
-- (cmms CreateSparePart: the product belongs to the company or is shared,
-- the warehouse's branch belongs to the company); products and warehouses
-- have no (company_id, id) key to pin it in a composite FK.
--
-- Existing rows get NULL in both columns, so no backfill and no finder
-- query are needed.
--
-- The down migration drops the index and both columns; the link values are
-- lost with them.

ALTER TABLE spare_parts
    ADD COLUMN product_id BIGINT REFERENCES products (id),
    ADD COLUMN warehouse_id BIGINT REFERENCES warehouses (id);

CREATE INDEX idx_spare_parts_product
    ON spare_parts (product_id)
    WHERE product_id IS NOT NULL;
