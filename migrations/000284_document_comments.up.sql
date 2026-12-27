-- Comments on a version of a document: about a page or a place in it, answered, and settled when nothing is left to do.
-- An answer belongs to a comment, not to another answer. The disposal of a version removes its comments, which may
-- repeat what the file said.
--
-- Locks: none that anybody waits for; the table is new.
SET lock_timeout = '5s';

CREATE TABLE document_comments (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL,
    document_version_id BIGINT NOT NULL,
    answers BIGINT,             -- the comment that this one answers
    page INT CHECK (page > 0),
    place TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL CHECK (body <> ''),
    written_by BIGINT NOT NULL REFERENCES users(id),
    written_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    settled_by BIGINT REFERENCES users(id),
    settled_at TIMESTAMPTZ,
    UNIQUE (company_id, document_version_id, id),
    FOREIGN KEY (company_id, document_version_id) REFERENCES document_versions (company_id, id) ON DELETE CASCADE,
    FOREIGN KEY (company_id, document_version_id, answers) REFERENCES document_comments (company_id, document_version_id, id) ON DELETE CASCADE,
    CHECK ((settled_at IS NULL) = (settled_by IS NULL)),
    CHECK (answers IS NULL OR page IS NULL AND place = '' AND settled_at IS NULL)
);

RESET lock_timeout;
