-- Who may do what with a document, for its pages and for the lists alike.
--
-- needed is READ, WRITE, APPROVE, SIGN or ADMIN. The entries of document_acls for
-- the document and for its classification count while they last:
--   * an entry that denies wins, also against the owner;
--   * the owner and whoever has an entry that allows it may do it. ADMIN allows
--     everything, and WRITE, APPROVE and SIGN include READ;
--   * something that nobody is allowed in particular is open to everybody who has the
--     permission for it, except ADMIN;
--   * nothing goes without READ.
-- in_company says that roles are read in the company of the document, as on the
-- profiles that do so for permissions.
--
-- Read-only checks before an upgrade. Entries were stored but not enforced so far.
-- These have a permission that means nothing:
--   SELECT id, document_id, classification_id, permission FROM document_acls WHERE permission NOT IN ('READ','WRITE','APPROVE','SIGN','ADMIN');
-- And these documents are no longer open to everybody with the permission:
--   SELECT d.company_id, d.document_number, a.permission, a.principal_type, a.principal_id FROM document_acls a
--     JOIN documents d ON d.company_id = a.company_id AND (d.id = a.document_id OR a.document_id IS NULL AND d.classification_id = a.classification_id)
--     WHERE a.effect = 'ALLOW' AND (a.expires_at IS NULL OR a.expires_at > NOW()) ORDER BY 1, 2, 3;
CREATE FUNCTION document_may(doc BIGINT, usr BIGINT, needed TEXT, in_company BOOLEAN) RETURNS BOOLEAN
LANGUAGE sql STABLE AS $$
    WITH d AS (SELECT * FROM documents WHERE id = doc),
    entries AS (
        SELECT a.permission, a.effect,
            CASE a.principal_type
                WHEN 'USER' THEN a.principal_id = usr
                WHEN 'ROLE' THEN CASE WHEN in_company
                    THEN EXISTS (SELECT 1 FROM rbac_user_role_assignments r WHERE r.user_id = usr AND r.role_id = a.principal_id
                        AND r.company_id = d.company_id AND r.valid_from <= NOW() AND (r.valid_to IS NULL OR r.valid_to > NOW()))
                    ELSE EXISTS (SELECT 1 FROM user_roles r WHERE r.user_id = usr AND r.role_id = a.principal_id) END
                ELSE FALSE
            END AS mine
        FROM d JOIN document_acls a ON a.company_id = d.company_id
            AND (a.document_id = d.id OR a.document_id IS NULL AND a.classification_id = d.classification_id)
        WHERE a.expires_at IS NULL OR a.expires_at > NOW()
    )
    SELECT COALESCE(BOOL_AND(
        NOT EXISTS (SELECT 1 FROM entries WHERE mine AND effect = 'DENY' AND permission = wanted)
        AND (d.owner_id = usr
            OR EXISTS (SELECT 1 FROM entries WHERE mine AND effect = 'ALLOW'
                AND (permission IN (wanted, 'ADMIN') OR wanted = 'READ' AND permission IN ('WRITE', 'APPROVE', 'SIGN')))
            OR wanted <> 'ADMIN' AND NOT EXISTS (SELECT 1 FROM entries WHERE effect = 'ALLOW' AND permission = wanted))
    ), FALSE)
    FROM d CROSS JOIN UNNEST(ARRAY['READ', needed]) AS wanted
$$;
