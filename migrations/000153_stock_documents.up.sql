-- A stock adjustment that adds goods had no cost and was booked at zero. The
-- line can now state one; without it the average cost applies.
-- Every stock transaction gets the company of its warehouse, which nothing
-- filled in until now.
--
-- Read-only pre-check, transactions whose company cannot be derived because
-- their warehouse was deleted; they keep none:
--   SELECT id, code FROM inventory_tx WHERE warehouse_id IS NULL;
--
-- Locks: adding a column without a default is instant. The UPDATE rewrites
-- inventory_tx rows and blocks nothing that reads or adds stock.
ALTER TABLE inventory_adjustment_lines ADD COLUMN unit_cost NUMERIC(14,4) CHECK (unit_cost >= 0 AND unit_cost <> 'NaN');

UPDATE inventory_tx t SET company_id = b.company_id
FROM warehouses w JOIN branches b ON b.id = w.branch_id
WHERE w.id = t.warehouse_id AND t.company_id IS NULL;
