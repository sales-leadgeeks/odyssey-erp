-- A purchase request number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
-- Rows without a company share one series. Read-only, how many there are:
--   SELECT COUNT(*) FROM prs WHERE company_id IS NULL;
--
-- Locks: prs is not readable while the index is built.
ALTER TABLE prs DROP CONSTRAINT prs_number_key,
    ADD CONSTRAINT prs_company_number_key UNIQUE NULLS NOT DISTINCT (company_id, number);
