-- The lists go, and with them who has which. What was quoted and ordered keeps its prices.
--
-- Locks: customers entirely for a moment. After 5 seconds of waiting it gives up and has changed nothing.
SET lock_timeout = '5s';
-- A row that existed before kept its own description and stays.
DELETE FROM permissions WHERE (name, description) IN (('sales.price.manage', 'Write price lists and choose whose they are'),
    ('sales.price.override', 'Type another price or a discount into a quotation or an order'));
ALTER TABLE customers DROP COLUMN customer_group_id, DROP COLUMN price_list_id;
DROP TABLE customer_groups, price_list_lines, price_list_periods, price_lists;
RESET lock_timeout;
