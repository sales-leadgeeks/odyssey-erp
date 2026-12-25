-- What leaves the stock takes from its lots, and what comes back returns to them.
ALTER TABLE inventory_tx ADD COLUMN returns_tx_id BIGINT REFERENCES inventory_tx(id) ON DELETE SET NULL;
CREATE INDEX idx_inventory_tx_returns ON inventory_tx(returns_tx_id) WHERE returns_tx_id IS NOT NULL;
ALTER TABLE inventory_tx_lines ADD COLUMN lot_assumed BOOLEAN NOT NULL DEFAULT FALSE; -- the system chose the lot
CREATE INDEX idx_inventory_tx_lines_lot ON inventory_tx_lines(lot_id) WHERE lot_id IS NOT NULL;
ALTER TABLE inventory_adjustment_lines ADD COLUMN lot_number TEXT NOT NULL DEFAULT '', ADD COLUMN expiry_date DATE;

-- Lots only grew until now. What they have beyond the stock is taken from them in the order in
-- which goods are taken from now on, from lots on hold last. What is left is an estimate until
-- somebody counts it. The old programs have to be stopped: they would add to lots and take
-- nothing. Pre-check, the products that this concerns:
--   SELECT l.warehouse_id,l.product_id,SUM(l.qty_on_hand) AS lots,MAX(b.qty) AS stock FROM inventory_lots l
--   LEFT JOIN inventory_balances b USING (warehouse_id,product_id) GROUP BY 1,2
--   HAVING SUM(l.qty_on_hand)>GREATEST(COALESCE(MAX(b.qty),0),0);
ALTER TABLE inventory_lots ADD COLUMN estimated BOOLEAN NOT NULL DEFAULT FALSE;
CREATE TABLE inventory_lot_corrections (
    lot_id BIGINT PRIMARY KEY REFERENCES inventory_lots(id) ON DELETE CASCADE,
    qty_before NUMERIC(14,4) NOT NULL,
    qty_after NUMERIC(14,4) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
WITH surplus AS (
    SELECT l.warehouse_id, l.product_id, SUM(l.qty_on_hand) - GREATEST(COALESCE(MAX(b.qty), 0), 0) AS qty
    FROM inventory_lots l LEFT JOIN inventory_balances b ON b.warehouse_id = l.warehouse_id AND b.product_id = l.product_id
    GROUP BY 1, 2 HAVING SUM(l.qty_on_hand) > GREATEST(COALESCE(MAX(b.qty), 0), 0)
), ordered AS (
    SELECT l.id, l.qty_on_hand, s.qty AS surplus,
        SUM(l.qty_on_hand) OVER (PARTITION BY l.warehouse_id, l.product_id ORDER BY EXISTS (SELECT 1 FROM qms_holds h WHERE h.lot_id = l.id AND h.status = 'ACTIVE'),
            COALESCE(l.expiry_date < CURRENT_DATE, FALSE), l.expiry_date NULLS LAST, l.received_at, l.id) - l.qty_on_hand AS before
    FROM inventory_lots l JOIN surplus s ON s.warehouse_id = l.warehouse_id AND s.product_id = l.product_id
), corrected AS (
    INSERT INTO inventory_lot_corrections (lot_id, qty_before, qty_after)
    SELECT id, qty_on_hand, qty_on_hand - LEAST(qty_on_hand, GREATEST(surplus - before, 0)) FROM ordered
    RETURNING lot_id, qty_after
)
UPDATE inventory_lots l SET qty_on_hand = c.qty_after, estimated = TRUE, updated_at = NOW() FROM corrected c WHERE c.lot_id = l.id;

-- A serial number is that of a product, and says with which movement the piece left.
ALTER TABLE inventory_serials DROP CONSTRAINT inventory_serials_serial_number_key;
ALTER TABLE inventory_serials ADD CONSTRAINT inventory_serials_product_serial_key UNIQUE (product_id, serial_number);
ALTER TABLE inventory_serials ADD COLUMN left_tx_id BIGINT REFERENCES inventory_tx(id) ON DELETE SET NULL, ADD COLUMN note TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_inventory_serials_left ON inventory_serials(left_tx_id) WHERE left_tx_id IS NOT NULL;
