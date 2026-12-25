-- Fails where two products have the same serial number: the earlier release allowed one.
ALTER TABLE inventory_serials DROP CONSTRAINT inventory_serials_product_serial_key;
ALTER TABLE inventory_serials ADD CONSTRAINT inventory_serials_serial_number_key UNIQUE (serial_number);
ALTER TABLE inventory_serials DROP COLUMN note, DROP COLUMN left_tx_id;
UPDATE inventory_lots l SET qty_on_hand = c.qty_before FROM inventory_lot_corrections c WHERE c.lot_id = l.id AND l.qty_on_hand = c.qty_after;
DROP TABLE inventory_lot_corrections;
ALTER TABLE inventory_lots DROP COLUMN estimated;
ALTER TABLE inventory_adjustment_lines DROP COLUMN expiry_date, DROP COLUMN lot_number;
ALTER TABLE inventory_tx_lines DROP COLUMN lot_assumed;
DROP INDEX idx_inventory_tx_lines_lot;
ALTER TABLE inventory_tx DROP COLUMN returns_tx_id;
