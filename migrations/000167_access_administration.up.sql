-- Whoever sets the password of somebody else knows it; the owner has to choose a new
-- one before doing anything else.
--
-- From this release on the worker takes a role out of user_roles once every
-- assignment of it is over. These people lose it:
--   SELECT u.email, r.name FROM user_roles ur JOIN users u ON u.id = ur.user_id JOIN roles r ON r.id = ur.role_id
--     JOIN rbac_user_role_assignments a ON a.user_id = ur.user_id AND a.role_id = ur.role_id
--     GROUP BY 1, 2 HAVING NOT BOOL_OR(a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
--     ORDER BY 1, 2;
--
-- Read-only check: roles that people hold without working in any company with them.
-- They work in the profiles that read permissions from user_roles, and only the
-- operator of the server sees these people; give them a company or take the role away:
--   SELECT u.email, r.name FROM user_roles ur JOIN users u ON u.id = ur.user_id JOIN roles r ON r.id = ur.role_id
--     WHERE NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = ur.user_id) ORDER BY 1, 2;
--
-- Locks: users for a moment. After 5 seconds of waiting for it the migration gives
-- up and has changed nothing; run "migrate force 166" and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE users ADD COLUMN password_change_required BOOLEAN NOT NULL DEFAULT FALSE;
RESET lock_timeout;
