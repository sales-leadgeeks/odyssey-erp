DELETE FROM rbac_user_role_assignments WHERE from_global;
ALTER TABLE rbac_user_role_assignments DROP COLUMN from_global;
