-- A role named in RBAC_GLOBAL_ROLES works in every company. Where rights are read in the active company, its holders
-- saw all companies and could do nothing in them. The server and the worker write such roles down for each company now
-- (access.SyncRoles); this column tells those rows apart, which go when the operator takes the role away.
--
-- No data has to be checked. The column has a constant default, so the table is locked for a moment only.
ALTER TABLE rbac_user_role_assignments ADD COLUMN from_global BOOLEAN NOT NULL DEFAULT FALSE;
