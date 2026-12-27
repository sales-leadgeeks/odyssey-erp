-- The text of documents is read by the worker, page by page, and searched in Indonesian and English.
--
-- Readings (doc_ocr_jobs): a version has at most one that is not finished. Of several that wait, the newest stays and
-- the others are closed as failed. The page says why there is no text (problem), and attempts ends a reading that stops
-- the worker again and again.
-- Text (doc_search_indices): one row for each page. What earlier releases read has no pages; it is cut into parts of
-- 50,000 letters, as the words of a very long text do not fit into one row. The index knew English only.
--
-- Locks: both tables, while the words are worked out: seconds for thousands of documents. Nothing but the text of
-- documents uses them. After 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force"
-- with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE doc_ocr_jobs
    ADD COLUMN requested_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN started_at TIMESTAMPTZ,
    ADD COLUMN problem VARCHAR(20) NOT NULL DEFAULT '',
    ADD COLUMN recognized BOOLEAN NOT NULL DEFAULT FALSE,   -- at least one page was a picture
    ADD COLUMN left_out INTEGER NOT NULL DEFAULT 0;         -- pages that were not read
UPDATE doc_ocr_jobs o SET status = 'FAILED', error_message = 'documents: a later reading of the same version waits', completed_at = NOW()
WHERE status IN ('PENDING', 'PROCESSING') AND EXISTS (SELECT 1 FROM doc_ocr_jobs n WHERE n.document_version_id = o.document_version_id AND n.status IN ('PENDING', 'PROCESSING') AND n.id > o.id);
CREATE UNIQUE INDEX doc_ocr_jobs_one_open ON doc_ocr_jobs (document_version_id) WHERE status IN ('PENDING', 'PROCESSING');
CREATE INDEX idx_doc_ocr_jobs_version ON doc_ocr_jobs (document_version_id, id DESC);

DROP INDEX uq_doc_search_indices_version;
DROP INDEX idx_doc_search_content;
DROP INDEX idx_doc_search_fts;
ALTER TABLE doc_search_indices ADD COLUMN page INTEGER NOT NULL DEFAULT 1 CHECK (page > 0);
INSERT INTO doc_search_indices (document_id, document_version_id, title, content, keywords, indexed_at, page)
SELECT i.document_id, i.document_version_id, i.title, SUBSTR(i.content, n * 50000 + 1, 50000), i.keywords, i.indexed_at, n + 1
FROM doc_search_indices i CROSS JOIN LATERAL GENERATE_SERIES(1, (LENGTH(i.content) - 1) / 50000) n WHERE LENGTH(i.content) > 50000;
UPDATE doc_search_indices SET content = LEFT(content, 50000) WHERE page = 1 AND LENGTH(content) > 50000;
ALTER TABLE doc_search_indices ADD COLUMN words TSVECTOR GENERATED ALWAYS AS (TO_TSVECTOR('indonesian', content) || TO_TSVECTOR('english', content)) STORED;
CREATE UNIQUE INDEX doc_search_indices_page ON doc_search_indices (document_version_id, page);
-- Without fastupdate: entries that wait for a vacuum make the planner read the whole table. Only the worker writes here.
CREATE INDEX idx_doc_search_words ON doc_search_indices USING GIN (words) WITH (fastupdate = off);

RESET lock_timeout;
