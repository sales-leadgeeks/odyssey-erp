-- The older release shows no files. Those that were taken off a record would seem to belong to it again, so their links go.
--
-- Locks: document_links, and with the keys that go users and document_versions, all three entirely, so that nobody reads
-- them either until it is done. After 5 seconds of waiting it gives up and has changed nothing.
SET lock_timeout = '5s';
DELETE FROM document_links WHERE removed_at IS NOT NULL;
ALTER TABLE document_links DROP CONSTRAINT document_links_version_fkey, DROP CONSTRAINT document_links_same_company, DROP CONSTRAINT document_links_removed,
    DROP COLUMN removed_at, DROP COLUMN removed_by, DROP COLUMN removed_reason;
RESET lock_timeout;
