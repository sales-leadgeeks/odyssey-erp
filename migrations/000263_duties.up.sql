-- Whoever holds two duties that check each other can hide a mistake, or worse. Such a combination in a company
-- needs a reason, which somebody else gives.
SET lock_timeout='5s';

CREATE TABLE duty_exceptions (
    company_id  BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    user_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    conflict    TEXT NOT NULL,                     -- the key in internal/access/duties.go
    reason      TEXT NOT NULL CHECK (BTRIM(reason)<>'' AND LENGTH(reason)<=500),
    assignments BIGINT[] NOT NULL,                 -- the roles that brought the pair then: another one needs another reason
    accepted_by BIGINT NOT NULL REFERENCES users(id) CHECK (accepted_by<>user_id),
    accepted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (company_id, user_id, conflict)
);
CREATE INDEX duty_exceptions_user ON duty_exceptions(user_id);

-- What the decision was about, as it was shown: roles, names and sign-ins change afterwards, also in other companies.
ALTER TABLE rbac_access_reviews ADD COLUMN record JSONB;
