-- After 5 seconds of waiting for a table this gives up and has changed nothing; run
-- "migrate force 167" and then try again.
SET lock_timeout = '5s';
ALTER TABLE rbac_user_role_assignments DROP COLUMN pending;
ALTER TABLE user_roles DROP COLUMN from_company;
ALTER TABLE users DROP COLUMN password_change_required;
RESET lock_timeout;
