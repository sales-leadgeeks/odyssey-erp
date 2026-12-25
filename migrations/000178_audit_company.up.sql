-- Whose event an audit record is. Until now some records said so in their details, and the
-- others were shown to every company. 000179 fills the column for older records.
--
-- There is no foreign key: a record goes on saying whose it was.
--
-- Locks: ACCESS EXCLUSIVE on audit_logs for a moment; nothing is rewritten.
ALTER TABLE audit_logs ADD COLUMN company_id BIGINT;
