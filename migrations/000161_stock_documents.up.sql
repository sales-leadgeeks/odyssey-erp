-- Goods that a stock adjustment or a stock take adds had no cost and were booked
-- at zero. A line can now state one; without it the average cost applies.
-- Every stock transaction gets the company of its warehouse, which nothing
-- filled in until now.
--
-- Read-only checks.
-- Transactions whose company cannot be derived because their warehouse was
-- deleted; they keep none:
--   SELECT id, code FROM inventory_tx WHERE warehouse_id IS NULL;
-- Drafts that an earlier release failed to post after it had booked a journal
-- for a line. Posting them now takes that journal back first; one that is not
-- wanted any more needs a manual journal against it:
--   SELECT a.number, e.number AS journal FROM inventory_adjustments a
--   JOIN journal_entries e ON e.source_module = 'INVENTORY.ADJUSTMENT' AND e.memo = 'Inventory Adjustment ' || a.number
--   WHERE a.status = 'DRAFT'
--   UNION ALL SELECT t.number, e.number FROM inventory_stock_takes t
--   JOIN journal_entries e ON e.source_module = 'INVENTORY.ADJUSTMENT' AND e.memo = 'Inventory Adjustment ' || t.number
--   WHERE t.status = 'DRAFT';
-- Receipts of which an earlier release booked only the first lines. Posting them
-- now books the rest:
--   SELECT DISTINCT g.id, g.number FROM grns g JOIN grn_lines l ON l.grn_id = g.id
--   JOIN inventory_tx t ON t.code = 'GRN-' || g.number || '-' || l.product_id WHERE g.status = 'DRAFT';
--
-- Locks: the UPDATE comes first, because it takes long and blocks nobody. The
-- columns at the end lock their tables for an instant. Rows that the previous
-- release adds afterwards have no company; repeat the UPDATE once it is gone.
UPDATE inventory_tx t SET company_id = b.company_id
FROM warehouses w JOIN branches b ON b.id = w.branch_id
WHERE w.id = t.warehouse_id AND t.company_id IS NULL;

ALTER TABLE inventory_adjustment_lines ADD COLUMN unit_cost NUMERIC(14,4) CHECK (unit_cost >= 0 AND unit_cost <> 'NaN');
ALTER TABLE inventory_stock_take_lines ADD COLUMN unit_cost NUMERIC(14,4) CHECK (unit_cost >= 0 AND unit_cost <> 'NaN');
