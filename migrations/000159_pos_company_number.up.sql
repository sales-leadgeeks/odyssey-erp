-- A purchase order number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
-- Rows without a company share one series. Read-only, how many there are:
--   SELECT COUNT(*) FROM pos WHERE company_id IS NULL;
--
-- Locks: pos is not readable while the index is built.
ALTER TABLE pos DROP CONSTRAINT pos_number_key,
    ADD CONSTRAINT pos_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);
