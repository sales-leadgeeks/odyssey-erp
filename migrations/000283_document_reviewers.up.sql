-- Several people review a version of a document: together or in turn, all of them or a number of them, by a day.
--
-- document_reviews holds what was asked for, one row for a version: once decided, or ended by a newer version, a version
-- is not reviewed again. A review from an earlier release has no row; all of its steps have to approve, as before.
-- document_review_steps has a row for each reviewer. Its status is PENDING while it is their turn, WAITING before,
-- APPROVED or REJECTED when they have decided, SKIPPED when the review ended without them, and PASSED_ON when somebody
-- else took their place, in a row of its own (passed_from).
--
-- Locks: document_versions against changes while one index is built, and document_review_steps for new columns, which
-- rewrite nothing. After 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force" with
-- the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE document_versions ADD CONSTRAINT document_versions_company_id_key UNIQUE (company_id, id);

CREATE TABLE document_reviews (
    document_version_id BIGINT PRIMARY KEY,
    company_id BIGINT NOT NULL,
    in_turn BOOLEAN NOT NULL,
    approvals_needed INT NOT NULL CHECK (approvals_needed > 0),
    due_on DATE,
    asked_by BIGINT NOT NULL REFERENCES users(id),
    asked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    overtaken_by BIGINT,        -- the newer version that ended it
    FOREIGN KEY (company_id, document_version_id) REFERENCES document_versions (company_id, id) ON DELETE CASCADE,
    FOREIGN KEY (company_id, overtaken_by) REFERENCES document_versions (company_id, id)
);

ALTER TABLE document_review_steps
    ADD COLUMN turn INT,        -- NULL in reviews of an earlier release, and where nobody was named
    ADD COLUMN passed_from BIGINT REFERENCES document_review_steps(id) ON DELETE CASCADE,
    ADD COLUMN passed_by BIGINT REFERENCES users(id),
    ADD COLUMN passed_why TEXT;
CREATE UNIQUE INDEX document_review_steps_person ON document_review_steps (document_version_id, reviewer_user_id)
    WHERE turn IS NOT NULL AND status <> 'PASSED_ON';

RESET lock_timeout;
