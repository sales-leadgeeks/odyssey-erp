-- A delivery order number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
--
-- Locks: delivery_orders is not readable while the index is built.
ALTER TABLE delivery_orders DROP CONSTRAINT delivery_orders_doc_number_key,
    ADD CONSTRAINT delivery_orders_company_number_key UNIQUE (company_id, doc_number);
