-- A goods receipt number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
-- Rows without a company share one series. Read-only, how many there are:
--   SELECT COUNT(*) FROM grns WHERE company_id IS NULL;
--
-- Locks: grns is not readable while the index is built.
ALTER TABLE grns DROP CONSTRAINT grns_number_key,
    ADD CONSTRAINT grns_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);
