-- Planning at fixed times, for companies that want it. Without a row that is active it runs when somebody presses the
-- button, as before.
--
-- Locks: ACCESS EXCLUSIVE on mrp_planning_runs for new columns, which rewrite nothing; SHARE on mrp_exceptions while an index
-- is built.
CREATE TABLE mrp_planning_timetables (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    active     BOOLEAN NOT NULL DEFAULT FALSE,
    weekdays   INT[] NOT NULL CHECK (CARDINALITY(weekdays) > 0 AND weekdays <@ ARRAY[0, 1, 2, 3, 4, 5, 6]), -- 0 is Sunday
    runs_at    TIME NOT NULL, -- on the clock of the business
    last_slot  TIMESTAMPTZ, -- for which time it ran last, or was given up
    failures   INT NOT NULL DEFAULT 0, -- so many tries have failed
    failed_for TIMESTAMPTZ, -- for this time
    failed_at  TIMESTAMPTZ, -- the last run that failed, until one works
    updated_by BIGINT NOT NULL REFERENCES users(id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- For which time a run was, NULL if somebody asked for it; and how much of it was not in the run before. Nobody knows that
-- of earlier runs.
ALTER TABLE mrp_planning_runs ADD COLUMN scheduled_for TIMESTAMPTZ, ADD COLUMN new_orders INT, ADD COLUMN new_findings INT;

-- Old runs are removed at night, and each of their proposals asks here whether something still points to it.
CREATE INDEX mrp_exceptions_recommendation ON mrp_exceptions (recommendation_id) WHERE recommendation_id IS NOT NULL;
