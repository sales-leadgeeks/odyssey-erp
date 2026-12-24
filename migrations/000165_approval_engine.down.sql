DROP INDEX idx_approval_requests_unapplied;
ALTER TABLE approval_requests DROP COLUMN applied_at;
ALTER TABLE approval_policies DROP COLUMN allow_requester;
