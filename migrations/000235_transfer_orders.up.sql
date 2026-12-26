-- Transfer orders move goods. Dispatch takes them out of one warehouse and a receipt brings them into another; until
-- then they are in no warehouse, and the order says how many are on the way and at which cost they left.
--
-- Existing orders: the earlier release changed the status only and moved no stock. One that it calls dispatched or in
-- transit has taken nothing out of its warehouse in the books, so it goes back to APPROVED, with a note that says when
-- it left. Whoever knows it dispatches it again, which moves the stock, or cancels it if somebody has corrected the
-- stock by hand. A received one stays as it is, and moves nothing any more; as much was sent as has arrived. To see them
-- before:
--   SELECT company_id, transfer_number, status, actual_dispatch_at FROM transfer_orders WHERE status IN ('DISPATCHED', 'IN_TRANSIT', 'RECEIVED') ORDER BY 1, 2;
--
-- Locks: transfer_orders and transfer_order_lines while the statements run, both small. After 5 seconds of waiting the
-- migration gives up and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE transfer_orders
    ADD COLUMN receipts INT NOT NULL DEFAULT 0,          -- how many have been posted
    ADD COLUMN reason TEXT NOT NULL DEFAULT '';          -- why it was cancelled, or closed with goods missing
UPDATE transfer_order_lines SET quantity_shipped = quantity_received WHERE quantity_received > COALESCE(quantity_shipped, 0);
ALTER TABLE transfer_order_lines
    ADD COLUMN quantity_lost NUMERIC(14,4),              -- never arrived, and written off
    ADD COLUMN unit_cost NUMERIC(14,4),                  -- at which the goods left
    ADD CONSTRAINT transfer_lines_never_more CHECK (quantity_shipped IS NULL
        OR COALESCE(quantity_received, 0) >= 0 AND COALESCE(quantity_lost, 0) >= 0 AND COALESCE(quantity_received, 0) + COALESCE(quantity_lost, 0) <= quantity_shipped);
SELECT keep_numbers_finite('transfer_order_lines');

UPDATE transfer_orders SET status = 'APPROVED', updated_at = NOW(), actual_dispatch_at = NULL,
    notes = CONCAT_WS(E'\n', NULLIF(notes, ''), 'Dikirim ' || COALESCE(TO_CHAR(actual_dispatch_at, 'YYYY-MM-DD'), '?') || ' tanpa membukukan stok / Dispatched ' || COALESCE(TO_CHAR(actual_dispatch_at, 'YYYY-MM-DD'), '?') || ' without booking the stock')
WHERE status IN ('DISPATCHED', 'IN_TRANSIT');

-- Goods may be carried by somebody who is in no list, and later by a load. Both kinds of transport at once stay refused.
ALTER TABLE transfer_orders
    DROP CONSTRAINT transfer_transport_assignment,
    DROP CONSTRAINT transfer_orders_status_check,
    ADD CONSTRAINT transfer_transport_assignment CHECK ((vehicle_id IS NULL) = (driver_id IS NULL) AND (vehicle_id IS NULL OR carrier_id IS NULL)) NOT VALID,
    ADD CONSTRAINT transfer_orders_status_check CHECK (status IN ('DRAFT', 'APPROVED', 'IN_TRANSIT', 'RECEIVED', 'CANCELLED'));

-- What has left one warehouse and has not come to the other. It belongs to the company and is worth what it cost there.
CREATE VIEW v_goods_in_transit AS
SELECT t.company_id, t.id AS transfer_order_id, t.transfer_number, t.from_warehouse_id, t.to_warehouse_id, t.planned_arrival_date, l.id AS line_id, l.product_id, r.qty, ROUND(r.qty * l.unit_cost, 2) AS value
FROM transfer_orders t
JOIN transfer_order_lines l ON l.transfer_order_id = t.id
CROSS JOIN LATERAL (SELECT l.quantity_shipped - COALESCE(l.quantity_received, 0) - COALESCE(l.quantity_lost, 0) AS qty) r
WHERE t.status = 'IN_TRANSIT' AND r.qty > 0;

-- Writing goods off that never arrived is what a stock adjustment does. Whoever may do that and sees transfers may do
-- this, and so may administrators.
INSERT INTO permissions (name, description) VALUES
    ('distribution.transfers.close', 'Close a transfer order whose goods did not all arrive, and write the rest off')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE p.name = 'distribution.transfers.close' AND (LOWER(TRIM(r.name)) IN ('admin', 'administrator')
    OR EXISTS (SELECT 1 FROM role_permissions g JOIN permissions o ON o.id = g.permission_id WHERE g.role_id = r.id AND o.name = 'inventory.edit')
   AND EXISTS (SELECT 1 FROM role_permissions g JOIN permissions o ON o.id = g.permission_id WHERE g.role_id = r.id AND o.name LIKE 'distribution.transfers.%'))
ON CONFLICT DO NOTHING;

RESET lock_timeout;
