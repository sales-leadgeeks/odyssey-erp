-- 000142: revoke the cmms/qms/documents grant from role 1 unless it is an admin role.
--
-- 000083 granted every cmms.%, qms.% and documents.% permission to
-- role_id = 1 on the assumption that role 1 is the administrator. On a
-- migrations-only database role 1 is 'Sales Manager' (000013), so that role
-- silently held every CMMS, QMS and document permission (FIND-022 in
-- docs/releases/v0.10-core-staging-certification.md). Until now only the
-- staging seeder revoked it (baseRevokeRoleOneSQL in
-- scripts/seed/staging/base_seed_prereqs.go); this migration uses the same
-- predicate: the grant is kept when role 1 is named admin or administrator
-- (case- and whitespace-insensitive, as in 000052).
--
-- Idempotent: a second run finds nothing to delete. Administrator roles get
-- these permissions from the seeders, not from this grant.
DO $$
DECLARE
    pending bigint;
    revoked bigint;
BEGIN
    SELECT COUNT(*) INTO pending
    FROM role_permissions rp
    JOIN roles r ON r.id = rp.role_id
    JOIN permissions p ON p.id = rp.permission_id
    WHERE rp.role_id = 1
      AND LOWER(TRIM(r.name)) NOT IN ('admin', 'administrator')
      AND (p.name LIKE 'cmms.%' OR p.name LIKE 'qms.%' OR p.name LIKE 'documents.%');

    RAISE NOTICE 'rbac: revoking % cmms/qms/documents grant(s) from role 1 (not an admin role)', pending;

    DELETE FROM role_permissions rp
    USING roles r, permissions p
    WHERE rp.role_id = 1 AND r.id = rp.role_id AND p.id = rp.permission_id
      AND LOWER(TRIM(r.name)) NOT IN ('admin', 'administrator')
      AND (p.name LIKE 'cmms.%' OR p.name LIKE 'qms.%' OR p.name LIKE 'documents.%');
    GET DIAGNOSTICS revoked = ROW_COUNT;

    RAISE NOTICE 'rbac: revoked % cmms/qms/documents grant(s) from role 1', revoked;
END
$$;
