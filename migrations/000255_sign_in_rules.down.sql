-- People sign in with their password again.
DROP TABLE password_links;
DROP INDEX idx_sessions_provider;
ALTER TABLE sessions DROP COLUMN provider_session;
ALTER TABLE user_identities DROP COLUMN connection_id, DROP COLUMN provider_session, DROP COLUMN signed_out_at;
DROP TABLE company_sign_in_exceptions;
DROP TABLE company_sign_in;
