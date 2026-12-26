-- =============================================================================
-- DOCUMENT CLASSIFICATIONS
-- =============================================================================

-- name: ListDocumentClassifications :many
SELECT id, company_id, code, name, description, default_retention_policy_id, requires_approval, requires_signature, allowed_extensions, max_size_bytes, sort_order, active, created_at, created_by
FROM document_classifications
WHERE company_id = $1
ORDER BY sort_order, code;

-- name: GetDocumentClassification :one
SELECT id, company_id, code, name, description, default_retention_policy_id, requires_approval, requires_signature, allowed_extensions, max_size_bytes, sort_order, active, created_at, created_by
FROM document_classifications
WHERE id = $1 AND company_id = $2;

-- =============================================================================
-- DOCUMENT CATEGORIES
-- =============================================================================

-- name: ListDocumentCategories :many
SELECT id, company_id, parent_id, code, name, description, default_classification_id, numbering_rule_id, active, created_at, created_by
FROM document_categories
WHERE company_id = $1
ORDER BY code;

-- name: GetDocumentCategory :one
SELECT id, company_id, parent_id, code, name, description, default_classification_id, numbering_rule_id, active, created_at, created_by
FROM document_categories
WHERE id = $1 AND company_id = $2;

-- name: InsertDocumentCategory :one
INSERT INTO document_categories (company_id, parent_id, code, name, description, active, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, company_id, parent_id, code, name, description, default_classification_id, numbering_rule_id, active, created_at, created_by;

-- =============================================================================
-- DOCUMENT NUMBERING RULES
-- =============================================================================

-- name: ListDocumentNumberingRules :many
SELECT id, company_id, code, name, prefix, suffix, pattern, sequence_start, sequence_current, scope, scope_id, active, created_at, created_by
FROM document_numbering_rules
WHERE company_id = $1
ORDER BY created_at;

-- name: TakeDocumentSequence :one
-- The number a document gets: that of the rule of its category, or of the company.
-- Two documents at once wait for each other here.
UPDATE document_numbering_rules r
SET sequence_current = r.sequence_current + 1
WHERE r.id = (SELECT n.id FROM document_numbering_rules n
              WHERE n.company_id = sqlc.arg(company_id) AND n.active
                AND (n.scope = 'CATEGORY' AND n.scope_id = sqlc.arg(category_id)::bigint OR n.scope = 'COMPANY')
              ORDER BY n.scope = 'CATEGORY' DESC, n.id LIMIT 1)
RETURNING r.id, r.prefix, r.suffix, r.pattern, (r.sequence_current - 1)::bigint AS number;

-- =============================================================================
-- DOCUMENTS
-- =============================================================================

-- name: InsertDocument :one
INSERT INTO documents (company_id, document_number, title, description, category_id, classification_id, numbering_rule_id, owner_id, status, created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id;

-- name: GetDocument :one
SELECT d.id, d.company_id, d.category_id, d.classification_id, d.numbering_rule_id,
       d.document_number, d.title, d.description, d.owner_id, d.status,
       d.effective_from, d.effective_to, d.current_version_id,
       d.migration_source, d.migration_source_id,
       d.created_at, d.created_by, d.updated_at, d.updated_by,
       c.name AS category_name, cl.name AS classification_name,
       u.name AS owner_name, co.name AS company_name
FROM documents d
LEFT JOIN document_categories c ON d.category_id = c.id
LEFT JOIN document_classifications cl ON d.classification_id = cl.id
LEFT JOIN users u ON d.owner_id = u.id
LEFT JOIN companies co ON d.company_id = co.id
WHERE d.id = $1 AND d.company_id = $2;

-- name: ListDocuments :many
SELECT d.id, d.company_id, d.category_id, d.classification_id, d.numbering_rule_id,
       d.document_number, d.title, d.description, d.owner_id, d.status,
       d.effective_from, d.effective_to, d.current_version_id,
       d.migration_source, d.migration_source_id,
       d.created_at, d.created_by, d.updated_at, d.updated_by,
       c.name AS category_name, cl.name AS classification_name,
       u.name AS owner_name, co.name AS company_name
FROM documents d
LEFT JOIN document_categories c ON d.category_id = c.id
LEFT JOIN document_classifications cl ON d.classification_id = cl.id
LEFT JOIN users u ON d.owner_id = u.id
LEFT JOIN companies co ON d.company_id = co.id
WHERE d.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(category_id)::bigint IS NULL OR d.category_id = sqlc.narg(category_id))
  AND (sqlc.narg(classification_id)::bigint IS NULL OR d.classification_id = sqlc.narg(classification_id))
  AND (sqlc.narg(owner_id)::bigint IS NULL OR d.owner_id = sqlc.narg(owner_id))
  AND (sqlc.arg(status)::text = '' OR d.status = sqlc.arg(status))
  AND (sqlc.arg(search)::text = '' OR d.title ILIKE '%' || sqlc.arg(search) || '%'
       OR d.description ILIKE '%' || sqlc.arg(search) || '%'
       OR d.document_number ILIKE '%' || sqlc.arg(search) || '%')
  AND (sqlc.arg(every)::boolean OR d.id NOT IN (SELECT documents_hidden(sqlc.arg(company_id)::bigint, sqlc.arg(viewer_id)::bigint, sqlc.arg(roles_in_company)::boolean)))
ORDER BY d.updated_at DESC, d.id DESC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: UpdateDocument :exec
UPDATE documents
SET title = $2, description = $3, category_id = $4, classification_id = $5,
    owner_id = $6, updated_by = $7, updated_at = NOW()
WHERE id = $1 AND company_id = $8;

-- name: DeleteDocument :execrows
UPDATE documents
SET status = 'ARCHIVED', updated_at = NOW()
WHERE id = $1 AND company_id = $2;

-- =============================================================================
-- DOCUMENT VERSIONS
-- =============================================================================

-- name: InsertDocumentVersion :one
INSERT INTO document_versions (company_id, document_id, version_number, blob_id, classification_id, change_summary, status, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id;

-- name: GetDocumentVersion :one
SELECT dv.id, dv.company_id, dv.document_id, dv.version_number, dv.version_label,
       dv.blob_id, dv.status, dv.classification_id, dv.change_summary,
       dv.review_snapshot, dv.approved_by, dv.approved_at, dv.effective_at,
       dv.superseded_at, dv.superseded_by_version_id, dv.created_by, dv.created_at,
       d.document_number AS document_number, d.title AS document_title,
       b.storage_key AS blob_storage_key, u.name AS created_by_name
FROM document_versions dv
LEFT JOIN documents d ON dv.document_id = d.id
LEFT JOIN storage_blobs b ON dv.blob_id = b.id
LEFT JOIN users u ON dv.created_by = u.id
WHERE dv.id = $1 AND dv.company_id = $2;

-- name: ListDocumentVersions :many
SELECT dv.id, dv.company_id, dv.document_id, dv.version_number, dv.version_label,
       dv.blob_id, dv.status, dv.classification_id, dv.change_summary,
       dv.review_snapshot, dv.approved_by, dv.approved_at, dv.effective_at,
       dv.superseded_at, dv.superseded_by_version_id, dv.created_by, dv.created_at,
       d.document_number AS document_number, d.title AS document_title,
       b.storage_key AS blob_storage_key, u.name AS created_by_name
FROM document_versions dv
LEFT JOIN documents d ON dv.document_id = d.id
LEFT JOIN storage_blobs b ON dv.blob_id = b.id
LEFT JOIN users u ON dv.created_by = u.id
WHERE dv.company_id = $1
  AND dv.document_id = $2
  AND ($3::text = '' OR dv.status = $3)
ORDER BY dv.version_number DESC
LIMIT $4 OFFSET $5;

-- name: GetLatestDocumentVersion :one
SELECT dv.id, dv.company_id, dv.document_id, dv.version_number, dv.version_label,
       dv.blob_id, dv.status, dv.classification_id, dv.change_summary,
       dv.review_snapshot, dv.approved_by, dv.approved_at, dv.effective_at,
       dv.superseded_at, dv.superseded_by_version_id, dv.created_by, dv.created_at,
       d.document_number AS document_number, d.title AS document_title,
       b.storage_key AS blob_storage_key, u.name AS created_by_name
FROM document_versions dv
LEFT JOIN documents d ON dv.document_id = d.id
LEFT JOIN storage_blobs b ON dv.blob_id = b.id
LEFT JOIN users u ON dv.created_by = u.id
WHERE dv.document_id = $1
ORDER BY dv.version_number DESC
LIMIT 1;

-- name: SetCurrentDocumentVersion :execrows
UPDATE documents
SET current_version_id = $2, updated_at = NOW()
WHERE id = $1 AND company_id = $3;

-- name: LockDocumentVersionStatus :one
-- Serialises what changes the state of one version, and keeps its document from being
-- archived meanwhile. The document is locked first, as when publishing.
SELECT v.status, d.status AS document_status
FROM document_versions v JOIN documents d ON d.id = v.document_id
WHERE v.id = $1 AND v.company_id = $2 FOR SHARE OF d FOR UPDATE OF v;

-- name: UpdateDocumentVersionStatus :exec
UPDATE document_versions
SET status = $2
WHERE id = $1 AND company_id = $3;

-- =============================================================================
-- STORAGE BLOBS
-- =============================================================================

-- name: GetStorageBlob :one
SELECT id, company_id, storage_key, storage_driver, bucket, size_bytes,
       checksum_sha256, declared_content_type, detected_content_type,
       encryption_metadata, malware_scan_status, malware_scan_details,
       metadata, reference_count, created_at, created_by
FROM storage_blobs
WHERE id = $1 AND company_id = $2;

-- =============================================================================
-- DOCUMENT ACLS
-- =============================================================================

-- name: ReplaceDocumentACL :many
-- Somebody has one entry for each permission. Another effect or time, or one that has
-- ended, gives way to the new entry; the same one again is left for the insert to refuse.
DELETE FROM document_acls a
WHERE a.company_id = sqlc.arg(company_id)::bigint
  AND a.document_id IS NOT DISTINCT FROM sqlc.narg(document_id)::bigint
  AND a.classification_id IS NOT DISTINCT FROM sqlc.narg(classification_id)::bigint
  AND a.principal_type = sqlc.arg(principal_type)::varchar
  AND a.principal_id = sqlc.arg(principal_id)::bigint
  AND a.permission = sqlc.arg(permission)::varchar
  AND (a.effect <> sqlc.arg(effect)::varchar OR a.expires_at IS DISTINCT FROM sqlc.narg(expires_at)::timestamptz OR a.expires_at <= NOW())
RETURNING a.id, a.effect, a.expires_at;

-- name: InsertDocumentACL :one
-- The table's UNIQUE key includes the nullable document_id/classification_id,
-- so it never fires for document grants (classification_id IS NULL); the
-- NOT EXISTS guard makes a repeated grant return no row instead.
INSERT INTO document_acls (company_id, document_id, classification_id, principal_type, principal_id, permission, effect, granted_by, expires_at)
SELECT sqlc.arg(company_id)::bigint, sqlc.narg(document_id)::bigint, sqlc.narg(classification_id)::bigint,
       sqlc.arg(principal_type)::varchar, sqlc.arg(principal_id)::bigint, sqlc.arg(permission)::varchar,
       sqlc.arg(effect)::varchar, sqlc.arg(granted_by)::bigint, sqlc.narg(expires_at)::timestamptz
WHERE NOT EXISTS (
    SELECT 1 FROM document_acls a
    WHERE a.company_id = sqlc.arg(company_id)::bigint
      AND a.document_id IS NOT DISTINCT FROM sqlc.narg(document_id)::bigint
      AND a.classification_id IS NOT DISTINCT FROM sqlc.narg(classification_id)::bigint
      AND a.principal_type = sqlc.arg(principal_type)::varchar
      AND a.principal_id = sqlc.arg(principal_id)::bigint
      AND a.permission = sqlc.arg(permission)::varchar
)
RETURNING id;

-- name: ListDocumentACLs :many
SELECT id, company_id, document_id, classification_id, principal_type, principal_id, permission, effect, granted_by, granted_at, expires_at
FROM document_acls
WHERE company_id = $1
  AND (sqlc.narg(document_id)::bigint IS NULL OR document_id = sqlc.narg(document_id))
  AND (sqlc.narg(classification_id)::bigint IS NULL OR classification_id = sqlc.narg(classification_id))
ORDER BY granted_at DESC, id DESC;

-- =============================================================================
-- DOCUMENT LINKS
-- =============================================================================

-- name: InsertDocumentLink :one
INSERT INTO document_links (company_id, document_version_id, target_module, target_id, target_company_id, link_type, description, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id;

-- name: DeleteDocumentLink :execrows
DELETE FROM document_links WHERE id = $1 AND company_id = $2;

-- name: ListDocumentLinks :many
SELECT id, company_id, document_version_id, target_module, target_id, target_company_id, link_type, description, created_at, created_by
FROM document_links
WHERE document_version_id = $1
ORDER BY created_at DESC;

-- =============================================================================
-- DOCUMENT REVIEW STEPS
-- =============================================================================

-- name: GetDocumentReviewStep :one
SELECT id, company_id, document_version_id, step_order, name,
       reviewer_role_id, reviewer_user_id, required_approvals, status, due_at, created_at
FROM document_review_steps
WHERE id = $1 AND company_id = $2;

-- name: InsertDocumentReviewStep :exec
INSERT INTO document_review_steps (company_id, document_version_id, step_order, name, reviewer_role_id, reviewer_user_id, required_approvals, status, due_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: UpdateReviewStepStatus :execrows
UPDATE document_review_steps
SET status = $2
WHERE id = $1 AND company_id = $3;

-- name: AreAllReviewStepsApproved :one
SELECT NOT EXISTS (
    SELECT 1
    FROM document_review_steps
    WHERE document_version_id = $1 AND status != 'APPROVED'
);

-- =============================================================================
-- DOCUMENT REVIEW DECISIONS
-- =============================================================================

-- name: InsertReviewDecision :one
INSERT INTO document_review_decisions (company_id, review_step_id, reviewer_id, decision, comment)
VALUES ($1, $2, $3, $4, $5)
RETURNING id;

-- =============================================================================
-- DOCUMENT ACCESS EVENTS
-- =============================================================================

-- name: InsertDocumentAccessEvent :exec
INSERT INTO document_access_events (company_id, document_version_id, actor_id, action, ip_address, user_agent)
VALUES ($1, $2, $3, $4, $5::inet, $6);

-- =============================================================================
-- USER ROLES (for ACL checking)
-- =============================================================================

-- =============================================================================
-- DOCUMENT SIGNATURES
-- =============================================================================

-- name: InsertDocumentSignatureChallenge :one
INSERT INTO document_signature_challenges (company_id, challenge_id, document_version_id, signer_id, meaning, policy_version, expiry)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING challenge_id;

-- name: GetDocumentSignatureChallenge :one
SELECT challenge_id, company_id, document_version_id, signer_id, meaning, policy_version, expiry, used, created_at
FROM document_signature_challenges
WHERE challenge_id = $1;

-- name: ConsumeDocumentSignatureChallenge :one
-- Atomically marks an unused, unexpired challenge as used. No row means the
-- challenge is unknown, already used or expired.
UPDATE document_signature_challenges
SET used = TRUE
WHERE challenge_id = $1 AND used = FALSE AND expiry > NOW()
RETURNING challenge_id, company_id, document_version_id, signer_id, meaning, policy_version, expiry, used, created_at;

-- name: InsertDocumentSignature :one
INSERT INTO document_signatures (company_id, document_version_id, challenge_id, signer_id, record_version, record_hash, meaning, policy_version, auth_method)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, company_id, document_version_id, challenge_id, signer_id, record_version, record_hash, meaning, policy_version, auth_method, signed_at;

-- name: InsertStorageBlob :one
INSERT INTO storage_blobs (
    company_id, storage_key, storage_driver, bucket, size_bytes, checksum_sha256, 
    declared_content_type, detected_content_type, malware_scan_status, created_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
) RETURNING id;

-- name: DeleteStorageBlob :exec
DELETE FROM storage_blobs
WHERE id = $1 AND company_id = $2;

-- name: CreateDocumentOCRJob :one
INSERT INTO doc_ocr_jobs (
    company_id, document_version_id, blob_id, status, created_at
) VALUES (
    $1, $2, $3, $4, NOW()
) RETURNING id;

-- name: GetDocumentOCRJob :one
SELECT * FROM doc_ocr_jobs WHERE id = $1 AND company_id = $2;

-- name: CompanyOfOCRJob :one
-- Nothing but the company, for a task that an earlier release has queued without it.
SELECT c.id FROM companies c JOIN doc_ocr_jobs j ON j.company_id = c.id WHERE j.id = @id;

-- name: UpdateDocumentOCRJob :execrows
UPDATE doc_ocr_jobs 
SET status = $2, extracted_text = $3, error_message = $4, completed_at = $5
WHERE id = $1 AND company_id = $6;

-- name: CreateCollaborationSession :one
INSERT INTO doc_collaboration_sessions (
    company_id, document_version_id, session_token, host_user_id, active, expires_at
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING id;

-- name: GetCollaborationSession :one
SELECT * FROM doc_collaboration_sessions
WHERE session_token = $1 AND active = true AND expires_at > NOW();

-- name: GetCollaborationSessionByID :one
SELECT id, company_id, document_version_id, session_token, host_user_id, active, created_at, expires_at
FROM doc_collaboration_sessions
WHERE id = $1 AND company_id = $2;

-- name: CreateCollaborationChange :one
INSERT INTO doc_collaboration_changes (session_id, actor_id, operation, payload, occurred_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, session_id, actor_id, operation, payload, occurred_at AS timestamp;

-- name: IndexDocumentSearch :one
-- A version that is read again replaces what was known of it.
INSERT INTO doc_search_indices (
    document_id, document_version_id, title, content, keywords, indexed_at
) VALUES (
    $1, $2, $3, $4, $5, NOW()
) ON CONFLICT (document_version_id) DO UPDATE SET document_id = EXCLUDED.document_id, title = EXCLUDED.title, content = EXCLUDED.content, keywords = EXCLUDED.keywords, indexed_at = NOW()
RETURNING id;

-- name: SearchDocumentsFullText :many
SELECT d.*, v.version_number
FROM doc_search_indices i
JOIN documents d ON i.document_id = d.id
JOIN document_versions v ON i.document_version_id = v.id
WHERE d.company_id = sqlc.arg(company_id)
AND (sqlc.arg(every)::boolean OR d.id NOT IN (SELECT documents_hidden(sqlc.arg(company_id)::bigint, sqlc.arg(viewer_id)::bigint, sqlc.arg(roles_in_company)::boolean)))
AND to_tsvector('english', coalesce(i.title, '') || ' ' || coalesce(i.content, '') || ' ' || coalesce(i.keywords, ''))
    @@ plainto_tsquery('english', sqlc.arg(query))
ORDER BY ts_rank(
    to_tsvector('english', coalesce(i.title, '') || ' ' || coalesce(i.content, '') || ' ' || coalesce(i.keywords, '')),
    plainto_tsquery('english', sqlc.arg(query))
) DESC
LIMIT sqlc.arg(row_limit);
