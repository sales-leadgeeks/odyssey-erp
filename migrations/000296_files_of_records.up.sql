-- Files attached to business records: document_links says which version of a document belongs to which record, and now
-- also who took it off again, when and why. target_module names the kind of record (package attachments). Nothing has
-- written to the table so far. A row that somebody put in by hand stays as it is: the new key is checked for new rows.
--
-- Locks: document_links entirely, for new columns that rewrite nothing. The new keys lock users and document_versions
-- against changes, while they can be read. After 5 seconds of waiting the migration gives up and has
-- changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE document_links
    ADD COLUMN removed_at TIMESTAMPTZ,
    ADD COLUMN removed_by BIGINT REFERENCES users(id),
    ADD COLUMN removed_reason TEXT NOT NULL DEFAULT '',
    ADD CONSTRAINT document_links_removed CHECK ((removed_at IS NULL) = (removed_by IS NULL)),
    ADD CONSTRAINT document_links_same_company CHECK (target_company_id = company_id) NOT VALID,
    ADD CONSTRAINT document_links_version_fkey FOREIGN KEY (company_id, document_version_id) REFERENCES document_versions (company_id, id) NOT VALID;
RESET lock_timeout;
