-- The logo of a company, for the head of what it sends to others. A small picture that the program has drawn again itself:
-- it is kept here, so that every backup and every process has it.
CREATE TABLE company_logos (
    company_id  BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('image/png', 'image/jpeg')),
    content     BYTEA NOT NULL CHECK (OCTET_LENGTH(content) BETWEEN 1 AND 3145728),
    uploaded_by BIGINT NOT NULL REFERENCES users(id),
    uploaded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
