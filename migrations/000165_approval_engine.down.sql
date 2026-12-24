DROP INDEX idx_approval_requests_document;
ALTER TABLE approval_requests DROP COLUMN applied_at;
ALTER TABLE approval_policies DROP COLUMN allow_requester;
