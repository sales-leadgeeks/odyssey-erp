-- Sessions can be ended by changing a number on the account, codes of the second
-- step work once, and there are codes for a lost phone.
--
-- Read-only checks.
-- Accounts whose second step is on without a secret; nobody can sign in to them.
-- "bootstrap-admin --reset-second-step <email>" switches it off:
--   SELECT id, email FROM users WHERE mfa_enabled AND COALESCE(totp_secret, '') = '';
--
-- The sessions table only lists who has signed in, and held the ids of the
-- sessions. It is emptied; from now on it holds their hashes. Nobody is signed out.
-- Locks: users for a moment. After 5 seconds of waiting for it the migration gives
-- up and has changed nothing; run "migrate force 165" and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE users
    ADD COLUMN session_epoch INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN totp_last_step BIGINT NOT NULL DEFAULT 0;

CREATE TABLE user_recovery_codes (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash  TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    used_at    TIMESTAMPTZ,
    UNIQUE (user_id, code_hash)
);

DELETE FROM sessions;
RESET lock_timeout;
