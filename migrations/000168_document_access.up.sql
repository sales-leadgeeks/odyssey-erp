-- Who may do what with a document, for its pages and for the lists alike.
--
-- needed is READ, WRITE, APPROVE, SIGN or ADMIN. The entries of document_acls for
-- the document and for its classification decide:
--   * an entry that denies wins while it lasts, also against the owner. Denying ADMIN
--     denies everything;
--   * the owner, and whoever has an entry that allows it and lasts, may do it. ADMIN
--     allows everything, and WRITE, APPROVE and SIGN include READ;
--   * something that nobody was ever allowed in particular is open to everybody who has
--     the permission for it, except ADMIN. When such an entry ends, the document stays
--     restricted until the entry is removed;
--   * nothing goes without READ.
-- in_company says that roles are read in the company of the document, as on the
-- profiles that do so for permissions.
--
-- document_may answers for one document, documents_hidden names all of a company that a
-- user may not read. They have to agree; TestTheListAgreesWithThePages compares them.
--
-- Read-only checks before an upgrade. Entries were stored but not enforced so far.
-- These have a permission that means nothing:
--   SELECT id, document_id, classification_id, permission FROM document_acls WHERE permission NOT IN ('READ','WRITE','APPROVE','SIGN','ADMIN');
-- And these documents are no longer open to everybody with the permission:
--   SELECT d.company_id, d.document_number, a.permission, a.principal_type, a.principal_id, a.expires_at FROM document_acls a
--     JOIN documents d ON d.company_id = a.company_id AND (d.id = a.document_id OR a.document_id IS NULL AND d.classification_id = a.classification_id)
--     WHERE a.effect = 'ALLOW' ORDER BY 1, 2, 3;
--
-- Order: migrate first and replace the programs then; going back, the programs first.
-- Every list of documents uses these functions.
--
-- Locks: documents against changes while the index is built. After 5 seconds of waiting
-- the migration gives up and has changed nothing; run "migrate force 167" and then the
-- migration again.
SET lock_timeout = '5s';

-- The entries that touch the rights of a user in a company, and whether they are theirs.
-- An entry that allows a role counts for whoever has it in the whole company; one that
-- denies also for whoever has it in a single branch.
CREATE FUNCTION document_entries(company BIGINT, usr BIGINT, in_company BOOLEAN)
RETURNS TABLE (document_id BIGINT, classification_id BIGINT, permission TEXT, allows BOOLEAN, lasts BOOLEAN, mine BOOLEAN)
LANGUAGE sql STABLE AS $$
    SELECT a.document_id, a.classification_id, a.permission::text, a.effect = 'ALLOW', a.expires_at IS NULL OR a.expires_at > NOW(),
        CASE a.principal_type
            WHEN 'USER' THEN a.principal_id = usr
            WHEN 'ROLE' THEN a.principal_id IN (
                SELECT r.role_id FROM user_roles r WHERE NOT in_company AND r.user_id = usr
                UNION ALL SELECT r.role_id FROM rbac_user_role_assignments r WHERE in_company AND r.user_id = usr AND r.company_id = company
                    AND r.branch_id IS NULL AND r.valid_from <= NOW() AND (r.valid_to IS NULL OR r.valid_to > NOW()))
                OR a.effect = 'DENY' AND in_company AND a.principal_id IN (
                    SELECT r.role_id FROM rbac_user_role_assignments r WHERE r.user_id = usr AND r.company_id = company
                        AND r.valid_from <= NOW() AND (r.valid_to IS NULL OR r.valid_to > NOW()))
            ELSE FALSE
        END
    FROM document_acls a WHERE a.company_id = company
$$;

CREATE FUNCTION document_may(doc BIGINT, usr BIGINT, needed TEXT, in_company BOOLEAN) RETURNS BOOLEAN
LANGUAGE sql STABLE AS $$
    WITH d AS MATERIALIZED (SELECT id, company_id, classification_id, owner_id FROM documents WHERE id = doc),
    entries AS MATERIALIZED (
        SELECT e.permission, e.allows, e.lasts, e.mine FROM d, document_entries(d.company_id, usr, in_company) e WHERE e.document_id = d.id
        UNION ALL
        SELECT e.permission, e.allows, e.lasts, e.mine FROM d, document_entries(d.company_id, usr, in_company) e WHERE e.document_id IS NULL AND e.classification_id = d.classification_id
    )
    SELECT COALESCE(BOOL_AND(
        NOT EXISTS (SELECT 1 FROM entries WHERE mine AND lasts AND NOT allows AND permission IN (wanted, 'ADMIN'))
        AND (d.owner_id = usr
            OR EXISTS (SELECT 1 FROM entries WHERE mine AND lasts AND allows
                AND (permission IN (wanted, 'ADMIN') OR wanted = 'READ' AND permission IN ('WRITE', 'APPROVE', 'SIGN')))
            OR wanted <> 'ADMIN' AND NOT EXISTS (SELECT 1 FROM entries WHERE allows AND permission = wanted))
    ), FALSE)
    FROM d CROSS JOIN UNNEST(ARRAY['READ', needed]) AS wanted
$$;

CREATE FUNCTION documents_hidden(company BIGINT, usr BIGINT, in_company BOOLEAN) RETURNS SETOF BIGINT
LANGUAGE sql STABLE AS $$
    WITH entries AS MATERIALIZED (SELECT * FROM document_entries(company, usr, in_company)),
    rules AS (
        SELECT document_id, classification_id,
            BOOL_OR(mine AND lasts AND NOT allows AND permission IN ('READ', 'ADMIN')) AS denied,
            BOOL_OR(mine AND lasts AND allows AND permission IN ('READ', 'WRITE', 'APPROVE', 'SIGN', 'ADMIN')) AS allowed,
            BOOL_OR(allows AND permission = 'READ') AS restricted
        FROM (SELECT document_id, NULL::bigint AS classification_id, permission, allows, lasts, mine FROM entries WHERE document_id IS NOT NULL
            UNION ALL SELECT NULL, classification_id, permission, allows, lasts, mine FROM entries WHERE document_id IS NULL) e
        GROUP BY document_id, classification_id
    )
    SELECT d.id FROM documents d
        LEFT JOIN rules a ON a.document_id = d.id
        LEFT JOIN rules b ON b.classification_id = d.classification_id
    WHERE d.company_id = company AND (a.denied OR b.denied OR (a.restricted OR b.restricted)
        AND NOT (COALESCE(a.allowed, FALSE) OR COALESCE(b.allowed, FALSE) OR d.owner_id = usr))
$$;

CREATE INDEX idx_documents_recent ON documents (company_id, updated_at DESC, id DESC);
RESET lock_timeout;
