-- People sign in with their password again, which they still have.
DROP TRIGGER user_identities_end ON users;
DROP FUNCTION user_identities_end();
DROP TABLE user_identities;
