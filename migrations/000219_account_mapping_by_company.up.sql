-- A company can choose accounts of its own for automatic journals. Until now one mapping served all of them, and a
-- company with a chart of accounts of its own could not post.
--
-- A row without a company holds for all companies, and one with a company takes its place there. Earlier releases ignored
-- company_id, so rows that have one served every company, and go on doing so. To see them before:
--   SELECT module, key, account_id, company_id FROM account_mappings WHERE company_id IS NOT NULL;
UPDATE account_mappings SET company_id = NULL WHERE company_id IS NOT NULL;
ALTER TABLE account_mappings DROP CONSTRAINT uq_account_mappings;
ALTER TABLE account_mappings ADD CONSTRAINT uq_account_mappings UNIQUE NULLS NOT DISTINCT (module, key, company_id);
