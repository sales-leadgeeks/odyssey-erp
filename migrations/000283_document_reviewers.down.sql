-- The older release asks everybody whose step is left, at once and by no number. In an open review nobody is skipped:
-- those whose turn had not come can decide right away, and the version is approved when all have. Who passed a review on
-- is left in the audit trail only.
SET lock_timeout = '5s';
UPDATE document_review_steps SET status = 'PENDING' WHERE status = 'WAITING';
DROP INDEX document_review_steps_person;
ALTER TABLE document_review_steps DROP COLUMN turn, DROP COLUMN passed_from, DROP COLUMN passed_by, DROP COLUMN passed_why;
DELETE FROM document_review_steps s WHERE status IN ('PASSED_ON', 'SKIPPED') AND NOT EXISTS (SELECT 1 FROM document_review_decisions d WHERE d.review_step_id = s.id);
DROP TABLE document_reviews;
ALTER TABLE document_versions DROP CONSTRAINT document_versions_company_id_key;
RESET lock_timeout;
