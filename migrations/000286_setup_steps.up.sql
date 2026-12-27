-- What a company does not need before its first posting, so that the page that lists what is missing leaves it alone: one
-- that only sells services has no warehouse.
SET lock_timeout='5s';
CREATE TABLE setup_steps_not_needed (
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    step       TEXT NOT NULL CHECK (step<>'' AND LENGTH(step)<=40),    -- the keys in internal/gettingstarted
    said_by    BIGINT NOT NULL REFERENCES users(id),
    said_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (company_id, step)
);
