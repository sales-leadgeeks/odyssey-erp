-- Who signs in with the identity provider of their company. Only new objects.

-- issuer and subject are what the provider calls the person. They belong to the company and not to a connection, so that
-- a connection with a new secret goes on with them.
CREATE TABLE user_identities (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    issuer TEXT NOT NULL CHECK (issuer <> ''),
    subject TEXT NOT NULL CHECK (subject <> ''),
    email TEXT NOT NULL DEFAULT '',
    linked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    used_at TIMESTAMPTZ,
    UNIQUE (company_id, issuer, subject),
    UNIQUE (user_id, company_id, issuer)
);

-- Whoever gets a new password because somebody else was in the account wants them out for good.
CREATE FUNCTION user_identities_end() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM user_identities WHERE user_id = NEW.id;
    RETURN NULL;
END;
$$;
CREATE TRIGGER user_identities_end AFTER UPDATE OF password_hash ON users
    FOR EACH ROW WHEN (OLD.password_hash IS DISTINCT FROM NEW.password_hash) EXECUTE FUNCTION user_identities_end();
