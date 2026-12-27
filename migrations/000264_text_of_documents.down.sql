-- The older release has one row for the text of a version, and its index holds 200,000 letters of any text for certain:
-- what goes beyond them is lost, and is read again by asking for it. Why a reading failed is in its message only.
SET lock_timeout = '5s';
DROP INDEX idx_doc_search_words;
DROP INDEX doc_search_indices_page;
ALTER TABLE doc_search_indices DROP COLUMN words;
UPDATE doc_search_indices i SET content = whole.content
FROM (SELECT document_version_id, MIN(page) AS page, LEFT(STRING_AGG(content, E'\n' ORDER BY page), 200000) AS content FROM doc_search_indices GROUP BY document_version_id) whole
WHERE whole.document_version_id = i.document_version_id AND whole.page = i.page;
DELETE FROM doc_search_indices i USING doc_search_indices first WHERE first.document_version_id = i.document_version_id AND first.page < i.page;
ALTER TABLE doc_search_indices DROP COLUMN page;
CREATE UNIQUE INDEX uq_doc_search_indices_version ON doc_search_indices (document_version_id);
CREATE INDEX idx_doc_search_content ON doc_search_indices USING gin (to_tsvector('english', content));
CREATE INDEX idx_doc_search_fts ON doc_search_indices USING gin (to_tsvector('english', coalesce(title, '') || ' ' || coalesce(content, '') || ' ' || coalesce(keywords, '')));

DROP INDEX idx_doc_ocr_jobs_version;
DROP INDEX doc_ocr_jobs_one_open;
ALTER TABLE doc_ocr_jobs DROP COLUMN requested_by, DROP COLUMN attempts, DROP COLUMN started_at, DROP COLUMN problem, DROP COLUMN recognized, DROP COLUMN left_out;
RESET lock_timeout;
