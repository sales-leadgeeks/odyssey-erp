-- A delivery return number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
--
-- Locks: return_delivery_orders is not readable while the index is built.
ALTER TABLE return_delivery_orders DROP CONSTRAINT return_delivery_orders_number_key,
    ADD CONSTRAINT return_delivery_orders_company_number_key UNIQUE (company_id, number);
