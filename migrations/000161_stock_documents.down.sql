-- The companies stay: they are right, and the earlier release ignores them.
ALTER TABLE inventory_adjustment_lines DROP COLUMN unit_cost;
ALTER TABLE inventory_stock_take_lines DROP COLUMN unit_cost;
