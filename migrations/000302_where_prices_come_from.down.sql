-- The prices stay; where they came from and why somebody typed another is lost.
-- Locks: the three tables entirely for a moment. After 5 seconds of waiting it gives up and has changed nothing.
SET lock_timeout = '5s';
ALTER TABLE quotation_lines DROP COLUMN price_source, DROP COLUMN price_list_period_id, DROP COLUMN price_listed, DROP COLUMN price_reason;
ALTER TABLE sales_order_lines DROP COLUMN price_source, DROP COLUMN price_list_period_id, DROP COLUMN price_listed, DROP COLUMN price_reason;
ALTER TABLE pos_ticket_lines DROP COLUMN price_source, DROP COLUMN price_list_period_id;
SELECT keep_numbers_finite('quotation_lines'), keep_numbers_finite('sales_order_lines');
RESET lock_timeout;
