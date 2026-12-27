-- The older release shows no files. Those that were taken off a record would seem to belong to it again, so their links go.
SET lock_timeout = '5s';
DELETE FROM document_links WHERE removed_at IS NOT NULL;
ALTER TABLE document_links DROP CONSTRAINT document_links_version_fkey, DROP CONSTRAINT document_links_same_company, DROP CONSTRAINT document_links_removed,
    DROP COLUMN removed_at, DROP COLUMN removed_by, DROP COLUMN removed_reason;
RESET lock_timeout;
