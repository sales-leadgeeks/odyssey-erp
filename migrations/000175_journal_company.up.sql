-- Whose entry a journal is. Until now only some documents said so, on their lines, and an
-- entry without a company was shown to every company. 000176 fills the column for what
-- was posted before.
--
-- Locks: ACCESS EXCLUSIVE on journal_entries for a moment; nothing is rewritten. Apply it
-- before the new programs start.
ALTER TABLE journal_entries ADD COLUMN company_id BIGINT REFERENCES companies(id) ON DELETE RESTRICT;
