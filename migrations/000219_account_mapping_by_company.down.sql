-- What companies chose for themselves has no place in the earlier schema.
DELETE FROM account_mappings WHERE company_id IS NOT NULL;
ALTER TABLE account_mappings DROP CONSTRAINT uq_account_mappings;
ALTER TABLE account_mappings ADD CONSTRAINT uq_account_mappings UNIQUE (module, key);
