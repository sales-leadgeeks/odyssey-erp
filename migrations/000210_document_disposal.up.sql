-- How long documents are kept, who may stop their disposal, and who decided it.
--
-- Locks: ACCESS EXCLUSIVE on document_retention, disposition_requests and legal_holds for new columns, which rewrite
-- nothing. The tables are small: until now only SQL could fill them.

-- automatic says that the program worked out the dates from the policy, and does so again when it changes. Rows that
-- somebody started by hand keep their dates. kept_until is the day until which somebody decided to keep a version.
ALTER TABLE document_retention ADD COLUMN automatic BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN kept_until DATE;

ALTER TABLE disposition_requests ADD COLUMN policy_id BIGINT REFERENCES retention_policies(id),
    ADD COLUMN decided_by BIGINT REFERENCES users(id),
    ADD COLUMN decided_at TIMESTAMPTZ,
    ADD COLUMN decision_note TEXT;
UPDATE disposition_requests SET decided_by = approved_by, decided_at = approved_at WHERE approved_by IS NOT NULL;

ALTER TABLE legal_holds ADD COLUMN released_reason TEXT;

-- Whether a hold keeps a version from being disposed of.
CREATE FUNCTION document_version_held(version BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM document_versions v JOIN documents d ON d.id = v.document_id JOIN legal_holds h ON h.company_id = v.company_id AND h.status = 'ACTIVE'
        WHERE v.id = version AND (
            h.scope_type IN ('COMPANY', 'ALL')
            OR h.scope_type = 'DOCUMENT' AND h.scope_id = d.id
            OR h.scope_type = 'DOCUMENT_VERSION' AND h.scope_id = v.id
            OR h.scope_type = 'CATEGORY' AND h.scope_id = d.category_id
            OR h.scope_type = 'CLASSIFICATION' AND h.scope_id IN (v.classification_id, d.classification_id)
            OR EXISTS (SELECT 1 FROM legal_hold_references r WHERE r.legal_hold_id = h.id AND r.document_version_id = v.id)))
$$;
