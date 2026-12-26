-- The earlier release cannot bring goods into a warehouse that are on the way: they would be lost.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM v_goods_in_transit) THEN
        RAISE EXCEPTION 'goods of transfer orders are on the way; receive them or close the orders first';
    END IF;
END $$;

DELETE FROM permissions WHERE (name, description) = ('distribution.transfers.close', 'Close a transfer order whose goods did not all arrive, and write the rest off');
DROP VIEW v_goods_in_transit;
-- Orders that went without a transport from the lists stay as they are.
ALTER TABLE transfer_orders
    DROP CONSTRAINT transfer_transport_assignment,
    DROP CONSTRAINT transfer_orders_status_check,
    DROP COLUMN receipts,
    DROP COLUMN reason,
    ADD CONSTRAINT transfer_transport_assignment CHECK (
        status IN ('DRAFT', 'APPROVED', 'CANCELLED') OR
        (vehicle_id IS NOT NULL AND driver_id IS NOT NULL AND carrier_id IS NULL) OR
        (vehicle_id IS NULL AND driver_id IS NULL AND carrier_id IS NOT NULL)) NOT VALID,
    ADD CONSTRAINT transfer_orders_status_check CHECK (status IN ('DRAFT', 'APPROVED', 'DISPATCHED', 'IN_TRANSIT', 'RECEIVED', 'CANCELLED'));
ALTER TABLE transfer_order_lines
    DROP CONSTRAINT transfer_lines_never_more,
    DROP COLUMN quantity_lost,
    DROP COLUMN unit_cost;
SELECT keep_numbers_finite('transfer_order_lines');
