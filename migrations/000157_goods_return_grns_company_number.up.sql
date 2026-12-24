-- A goods return number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
--
-- Locks: goods_return_grns is not readable while the index is built.
ALTER TABLE goods_return_grns DROP CONSTRAINT goods_return_grns_number_key,
    ADD CONSTRAINT goods_return_grns_company_number_key UNIQUE (company_id, number);
