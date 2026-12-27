-- Goods of a transfer order that never got there can come back to the warehouse that they left.
--
-- Locks: transfer_order_lines while the statements run, a small table. After 5 seconds of waiting the migration gives up
-- and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE transfer_order_lines
    ADD COLUMN quantity_back NUMERIC(14,4),              -- is in the warehouse again that it left
    DROP CONSTRAINT transfer_lines_never_more,
    ADD CONSTRAINT transfer_lines_never_more CHECK (quantity_shipped IS NULL
        OR COALESCE(quantity_received, 0) >= 0 AND COALESCE(quantity_lost, 0) >= 0 AND COALESCE(quantity_back, 0) >= 0
        AND COALESCE(quantity_received, 0) + COALESCE(quantity_lost, 0) + COALESCE(quantity_back, 0) <= quantity_shipped);
SELECT keep_numbers_finite('transfer_order_lines');

CREATE OR REPLACE VIEW v_goods_in_transit AS
SELECT t.company_id, t.id AS transfer_order_id, t.transfer_number, t.from_warehouse_id, t.to_warehouse_id, t.planned_arrival_date, l.id AS line_id, l.product_id, r.qty, ROUND(r.qty * l.unit_cost, 2) AS value
FROM transfer_orders t
JOIN transfer_order_lines l ON l.transfer_order_id = t.id
CROSS JOIN LATERAL (SELECT l.quantity_shipped - COALESCE(l.quantity_received, 0) - COALESCE(l.quantity_lost, 0) - COALESCE(l.quantity_back, 0) AS qty) r
WHERE t.status = 'IN_TRANSIT' AND r.qty > 0;

RESET lock_timeout;
