-- The revaluation of foreign currency at the end of a month: one run for a company and a month, with its two journals and
-- what it valued.
--
-- The tables of 000053 for this were never written by the program, only by a test. They are dropped, and the migration
-- stops if they hold something after all, such as rows of that test:
--   SELECT * FROM fx_revaluations; SELECT * FROM fx_revaluation_reversals; SELECT * FROM fx_revaluation_idempotency;
-- Look at the rows, delete them if nobody needs them, tell the tool that it stands at 215 (migrate force 215), and
-- migrate again.
--
-- Locks: ACCESS EXCLUSIVE on the three tables that are dropped, which nothing reads.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM fx_revaluations) OR EXISTS (SELECT 1 FROM fx_revaluation_reversals) OR EXISTS (SELECT 1 FROM fx_revaluation_idempotency) THEN
        RAISE EXCEPTION 'fx_revaluations holds rows that no release has written; look at them before migrating';
    END IF;
END $$;

DROP TABLE fx_revaluation_reversals;
DROP TABLE fx_revaluation_idempotency;
DROP TABLE fx_revaluations;

CREATE TABLE fx_revaluation_runs (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE RESTRICT,
    period_id BIGINT NOT NULL REFERENCES periods(id) ON DELETE RESTRICT,
    as_of DATE NOT NULL, -- the journal is of this day, and its reversal of the next
    gain NUMERIC(20, 2) NOT NULL CHECK (gain >= 0 AND gain <> 'NaN'),
    loss NUMERIC(20, 2) NOT NULL CHECK (loss >= 0 AND loss <> 'NaN'),
    posted_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    posted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    undone_by BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    undone_at TIMESTAMPTZ,
    undone_reason TEXT NOT NULL DEFAULT '',
    CHECK ((undone_by IS NULL) = (undone_at IS NULL))
);
CREATE UNIQUE INDEX uq_fx_revaluation_runs_once ON fx_revaluation_runs (company_id, period_id) WHERE undone_at IS NULL;
CREATE INDEX idx_fx_revaluation_runs_period ON fx_revaluation_runs (period_id);

CREATE TABLE fx_revaluation_lines (
    run_id BIGINT NOT NULL REFERENCES fx_revaluation_runs(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('AR_INVOICE', 'AP_INVOICE', 'AR_CREDIT', 'AP_CREDIT')),
    document_id BIGINT NOT NULL,
    number TEXT NOT NULL,
    party TEXT NOT NULL,
    currency TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    amount NUMERIC(20, 2) NOT NULL CHECK (amount <> 0 AND amount <> 'NaN'),
    carried NUMERIC(20, 2) NOT NULL CHECK (carried <> 'NaN'),
    rate NUMERIC(20, 10) NOT NULL CHECK (rate > 0 AND rate <> 'NaN'),
    rate_date DATE NOT NULL,
    rate_source TEXT NOT NULL,
    value NUMERIC(20, 2) NOT NULL CHECK (value <> 'NaN'),
    PRIMARY KEY (run_id, kind, document_id)
);
