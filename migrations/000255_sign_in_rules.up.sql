-- A company can have its people sign in with its identity provider only, that provider can sign them out, and whoever has
-- forgotten a password gets a link by email. New tables, and columns without a default, for which two tables are locked
-- for a moment.
CREATE TABLE company_sign_in (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    connection_id BIGINT NOT NULL REFERENCES connector_connections(id) ON DELETE CASCADE,
    required_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    required_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- Those who can use their password nevertheless, for the day on which the provider does not answer.
CREATE TABLE company_sign_in_exceptions (
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    added_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (company_id, user_id)
);

-- Sessions that began at the provider before this moment are over.
ALTER TABLE user_identities ADD COLUMN signed_out_at TIMESTAMPTZ,
    ADD COLUMN provider_session TEXT, -- the last one, also while its second step is still to come
    ADD COLUMN connection_id BIGINT REFERENCES connector_connections(id) ON DELETE SET NULL; -- through which it was used last
-- What the provider calls the session, by which some of them say which one has ended.
ALTER TABLE sessions ADD COLUMN provider_session TEXT;
CREATE INDEX idx_sessions_provider ON sessions (provider_session) WHERE provider_session IS NOT NULL;

-- Links with which somebody can choose a new password. Only a digest is kept: whoever reads the table cannot use them.
CREATE TABLE password_links (
    token_digest TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_epoch INTEGER NOT NULL, -- of the account when it was asked for: a password chosen since is newer
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_password_links_user ON password_links (user_id);
