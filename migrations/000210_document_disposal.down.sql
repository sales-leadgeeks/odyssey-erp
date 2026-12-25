-- The release before proposes again what somebody decided to keep, and does not know who refused a disposal. Requests
-- that were withdrawn are read by it as decided.
DROP FUNCTION document_version_held(BIGINT);
DROP FUNCTION document_version_kept(BIGINT);
DELETE FROM document_retention WHERE expiry_date IS NULL;
DROP FUNCTION document_category_path(BIGINT);
ALTER TABLE legal_holds DROP COLUMN released_reason;
ALTER TABLE disposition_requests DROP COLUMN decision_note, DROP COLUMN decided_at, DROP COLUMN decided_by, DROP COLUMN policy_id;
ALTER TABLE document_versions DROP COLUMN kept_until;
ALTER TABLE document_retention DROP COLUMN automatic, ALTER COLUMN trigger_date SET NOT NULL, ALTER COLUMN expiry_date SET NOT NULL;
