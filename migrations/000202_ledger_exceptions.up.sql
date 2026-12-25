-- Entries that the ledger check has found and somebody has accepted with a reason: what is wrong with them
-- cannot always be corrected, and must not keep a month open for ever.
CREATE TABLE ledger_exceptions (
    je_id       BIGINT NOT NULL REFERENCES journal_entries(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL,
    reason      TEXT NOT NULL CHECK (LENGTH(TRIM(reason)) > 0),
    accepted_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    accepted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (je_id, kind)
);
