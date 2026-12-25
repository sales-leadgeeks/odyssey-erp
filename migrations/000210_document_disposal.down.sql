-- The release before proposes again what somebody decided to keep, and does not know who refused a disposal. Requests
-- that were withdrawn are read by it as decided.
DROP FUNCTION document_version_held(BIGINT);
ALTER TABLE legal_holds DROP COLUMN released_reason;
ALTER TABLE disposition_requests DROP COLUMN decision_note, DROP COLUMN decided_at, DROP COLUMN decided_by, DROP COLUMN policy_id;
ALTER TABLE document_retention DROP COLUMN kept_until, DROP COLUMN automatic;
