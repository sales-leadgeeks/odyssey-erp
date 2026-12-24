-- The earlier release cannot read an encrypted secret of the second step and would
-- lock these accounts out. Switch their second step off first, with
-- "bootstrap-admin --reset-second-step <email>":
--   SELECT id, email FROM users WHERE totp_secret LIKE 'v1:%';
-- When this migration has refused, it has changed nothing: run "migrate force 166"
-- before trying again.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE totp_secret LIKE 'v1:%') THEN
        RAISE EXCEPTION 'accounts with an encrypted second step exist; see the top of 000166_sign_in.down.sql';
    END IF;
END $$;
DROP TABLE user_recovery_codes;
ALTER TABLE users DROP COLUMN totp_last_step, DROP COLUMN session_epoch;
