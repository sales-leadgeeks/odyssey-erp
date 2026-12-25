-- How long documents are kept, who may stop their disposal, and who decided it.
--
-- Locks: ACCESS EXCLUSIVE on document_retention, document_versions, disposition_requests and legal_holds for new
-- columns, which rewrite nothing. Except for the versions the tables are small: until now only SQL could fill them.

-- automatic says that the program worked out the dates from the policy, and does so again when it changes. Rows that
-- somebody started by hand keep their dates.
-- One without dates belongs to a policy whose event has not happened: it keeps the version without an end.
ALTER TABLE document_retention ADD COLUMN automatic BOOLEAN NOT NULL DEFAULT FALSE,
    ALTER COLUMN trigger_date DROP NOT NULL, ALTER COLUMN expiry_date DROP NOT NULL;
-- The day until which somebody decided to keep a version, whatever a policy says.
ALTER TABLE document_versions ADD COLUMN kept_until DATE;

ALTER TABLE disposition_requests ADD COLUMN policy_id BIGINT REFERENCES retention_policies(id),
    ADD COLUMN decided_by BIGINT REFERENCES users(id),
    ADD COLUMN decided_at TIMESTAMPTZ,
    ADD COLUMN decision_note TEXT;
UPDATE disposition_requests SET decided_by = approved_by, decided_at = approved_at WHERE approved_by IS NOT NULL;
-- An earlier release gave up a disposal that failed or met a hold, for good. They are proposed again.
UPDATE document_retention r SET status = 'ACTIVE' WHERE r.status = 'EXPIRED'
    AND NOT EXISTS (SELECT 1 FROM disposition_requests q WHERE q.document_version_id = r.document_version_id AND q.status IN ('PENDING', 'APPROVED', 'EXECUTED', 'REJECTED'));

ALTER TABLE legal_holds ADD COLUMN released_reason TEXT;

-- A category and those above it, the nearest first.
CREATE FUNCTION document_category_path(category BIGINT) RETURNS BIGINT[] LANGUAGE sql STABLE AS $$
    WITH RECURSIVE up(id, parent_id, depth) AS (
        SELECT id, parent_id, 1 FROM document_categories WHERE id = category
        UNION ALL SELECT c.id, c.parent_id, up.depth + 1 FROM document_categories c JOIN up ON c.id = up.parent_id WHERE up.depth < 50)
    SELECT COALESCE(ARRAY_AGG(id ORDER BY depth), '{}') FROM up
$$;

-- Whether a policy or a decision still keeps a version.
CREATE FUNCTION document_version_kept(version BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (SELECT 1 FROM document_retention r WHERE r.document_version_id = version AND (r.expiry_date IS NULL OR r.expiry_date > NOW()))
        OR EXISTS (SELECT 1 FROM document_versions v WHERE v.id = version AND v.kept_until > CURRENT_DATE)
$$;

-- Whether a hold keeps a version from being disposed of. One on a category covers those below it.
CREATE FUNCTION document_version_held(version BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM document_versions v JOIN documents d ON d.id = v.document_id JOIN legal_holds h ON h.company_id = v.company_id AND h.status = 'ACTIVE'
        WHERE v.id = version AND (
            h.scope_type IN ('COMPANY', 'ALL')
            OR h.scope_type = 'DOCUMENT' AND h.scope_id = d.id
            OR h.scope_type = 'DOCUMENT_VERSION' AND h.scope_id = v.id
            OR h.scope_type = 'CLASSIFICATION' AND h.scope_id IN (v.classification_id, d.classification_id)
            OR h.scope_type = 'CATEGORY' AND h.scope_id = ANY(document_category_path(d.category_id))
            OR EXISTS (SELECT 1 FROM legal_hold_references r WHERE r.legal_hold_id = h.id AND r.document_version_id = v.id)))
$$;
