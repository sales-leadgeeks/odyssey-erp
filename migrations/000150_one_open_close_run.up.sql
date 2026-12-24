-- One close run at a time per period. The application checks this before it
-- starts a run, but two starts at the same moment could both pass that check.
--
-- Pre-check (read-only); it must return no rows:
--   SELECT period_id, ARRAY_AGG(id ORDER BY id) AS runs FROM period_close_runs
--   WHERE status IN ('DRAFT', 'IN_PROGRESS') GROUP BY period_id HAVING COUNT(*) > 1;
-- Cancel all but one of the runs it lists, on the page of each run.
--
-- Building the index blocks writes to period_close_runs; the table holds a few
-- rows per period.
DO $$
DECLARE
    doubled TEXT;
BEGIN
    SELECT STRING_AGG(period_id::text, ', ' ORDER BY period_id) INTO doubled
    FROM (SELECT period_id FROM period_close_runs WHERE status IN ('DRAFT', 'IN_PROGRESS')
          GROUP BY period_id HAVING COUNT(*) > 1) d;
    IF doubled IS NOT NULL THEN
        RAISE EXCEPTION 'accounting periods with more than one open close run: %. Cancel all but one run each, run migrate force 149, then migrate again', doubled;
    END IF;
END $$;

CREATE UNIQUE INDEX uq_period_close_runs_open ON period_close_runs (period_id) WHERE status IN ('DRAFT', 'IN_PROGRESS');
