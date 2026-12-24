-- users.password_change_required: whoever sets the password of somebody else knows
-- it; the owner has to choose a new one before doing anything else.
--
-- user_roles.from_company: the role was given in a company, so it goes when it is held
-- in none any more. Rows without the mark were given by the operator of the server and
-- are never taken away by the application. Every row whose role the user has or had in
-- a company gets the mark.
--
-- rbac_user_role_assignments.pending: given ahead of time, and to be put into
-- user_roles when it begins.
--
-- Read-only checks. The worker takes a role out of user_roles once every assignment of
-- it is over. These people lose it with its first run:
--   SELECT u.email, r.name FROM user_roles ur JOIN users u ON u.id = ur.user_id JOIN roles r ON r.id = ur.role_id
--     JOIN rbac_user_role_assignments a ON a.user_id = ur.user_id AND a.role_id = ur.role_id
--     GROUP BY 1, 2 HAVING NOT BOOL_OR(a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
--     ORDER BY 1, 2;
-- Roles that people hold without having worked in any company with them. They count in
-- the profiles that read permissions from user_roles, and only the operator changes them:
--   SELECT u.email, r.name FROM user_roles ur JOIN users u ON u.id = ur.user_id JOIN roles r ON r.id = ur.role_id
--     WHERE NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = ur.user_id AND a.role_id = ur.role_id) ORDER BY 1, 2;
-- Roles held in a company that have no row in user_roles. They count on v0.11-finance,
-- except for the permissions roles.* and system.*, and not elsewhere, and stay so. Until
-- they have one, their holders cannot administer colleagues whose role has such
-- permissions; where the row is only missing, insert it with from_company = TRUE:
--   SELECT DISTINCT u.email, r.name FROM rbac_user_role_assignments a JOIN users u ON u.id = a.user_id JOIN roles r ON r.id = a.role_id
--     WHERE (a.valid_to IS NULL OR a.valid_to > NOW()) AND NOT EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id = a.user_id AND ur.role_id = a.role_id) ORDER BY 1, 2;
-- An account can be changed only by administrators of every company its owner belongs
-- to, and roles that have ended count. Migration 000124 gave everybody their roles in
-- every company; those that were ended since, because they had never been real, are:
--   SELECT u.email, c.code, r.name, a.valid_to FROM rbac_user_role_assignments a JOIN users u ON u.id = a.user_id
--     JOIN companies c ON c.id = a.company_id JOIN roles r ON r.id = a.role_id
--     WHERE a.valid_from = TIMESTAMPTZ '1970-01-01 00:00:00+00' AND a.valid_to <= NOW() ORDER BY 1, 2, 3;
-- Delete the rows of people who never worked in that company, or its administrators
-- have to be asked for each change of their account.
--
-- Locks: the three tables for a moment. After 5 seconds of waiting for one the
-- migration gives up and has changed nothing; run "migrate force 166" and then the
-- migration again.
SET lock_timeout = '5s';
ALTER TABLE users ADD COLUMN password_change_required BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE user_roles ADD COLUMN from_company BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE rbac_user_role_assignments ADD COLUMN pending BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE user_roles ur SET from_company = TRUE
    WHERE EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = ur.user_id AND a.role_id = ur.role_id);
RESET lock_timeout;
