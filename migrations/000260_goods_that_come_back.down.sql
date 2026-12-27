-- The earlier release would count goods that came back as still on their way, or as lost.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transfer_order_lines WHERE quantity_back > 0) THEN
        RAISE EXCEPTION 'goods of transfer orders have come back (quantity_back of transfer_order_lines), which the earlier release does not know; keep a copy and empty it first';
    END IF;
END $$;

CREATE OR REPLACE VIEW v_goods_in_transit AS
SELECT t.company_id, t.id AS transfer_order_id, t.transfer_number, t.from_warehouse_id, t.to_warehouse_id, t.planned_arrival_date, l.id AS line_id, l.product_id, r.qty, ROUND(r.qty * l.unit_cost, 2) AS value
FROM transfer_orders t
JOIN transfer_order_lines l ON l.transfer_order_id = t.id
CROSS JOIN LATERAL (SELECT l.quantity_shipped - COALESCE(l.quantity_received, 0) - COALESCE(l.quantity_lost, 0) AS qty) r
WHERE t.status = 'IN_TRANSIT' AND r.qty > 0;
ALTER TABLE transfer_order_lines
    DROP CONSTRAINT transfer_lines_never_more,
    DROP COLUMN quantity_back,
    ADD CONSTRAINT transfer_lines_never_more CHECK (quantity_shipped IS NULL
        OR COALESCE(quantity_received, 0) >= 0 AND COALESCE(quantity_lost, 0) >= 0 AND COALESCE(quantity_received, 0) + COALESCE(quantity_lost, 0) <= quantity_shipped);
SELECT keep_numbers_finite('transfer_order_lines');
