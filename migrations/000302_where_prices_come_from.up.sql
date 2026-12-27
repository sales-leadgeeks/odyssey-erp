-- Lines of quotations, orders and tickets say where their price came from. price_source is CUSTOMER, GROUP or DEFAULT for
-- a price of a list, whose validity is price_list_period_id; PRODUCT for the price of the product; TYPED for what somebody
-- typed, with their reason and the price that held; and SHOP for what a customer of a web shop has paid. Lines of earlier
-- releases do not know.
--
-- Locks: the three tables entirely. The columns rewrite nothing, but quotation_lines and sales_order_lines are read once
-- for the check on numbers, a second or two for a million rows. After 5 seconds of waiting it gives up and has changed
-- nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE quotation_lines
    ADD COLUMN price_source TEXT CHECK (price_source IN ('CUSTOMER', 'GROUP', 'DEFAULT', 'PRODUCT', 'TYPED')),
    ADD COLUMN price_list_period_id BIGINT REFERENCES price_list_periods(id),
    ADD COLUMN price_listed NUMERIC(18,2),
    ADD COLUMN price_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE sales_order_lines
    ADD COLUMN price_source TEXT CHECK (price_source IN ('CUSTOMER', 'GROUP', 'DEFAULT', 'PRODUCT', 'TYPED', 'SHOP')),
    ADD COLUMN price_list_period_id BIGINT REFERENCES price_list_periods(id),
    ADD COLUMN price_listed NUMERIC(18,2),
    ADD COLUMN price_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE pos_ticket_lines
    ADD COLUMN price_source TEXT CHECK (price_source IN ('DEFAULT', 'PRODUCT')),
    ADD COLUMN price_list_period_id BIGINT REFERENCES price_list_periods(id);
SELECT keep_numbers_finite('quotation_lines'), keep_numbers_finite('sales_order_lines');
CREATE INDEX quotation_lines_price_list ON quotation_lines (price_list_period_id) WHERE price_list_period_id IS NOT NULL;
CREATE INDEX sales_order_lines_price_list ON sales_order_lines (price_list_period_id) WHERE price_list_period_id IS NOT NULL;
CREATE INDEX pos_ticket_lines_price_list ON pos_ticket_lines (price_list_period_id) WHERE price_list_period_id IS NOT NULL;
RESET lock_timeout;
