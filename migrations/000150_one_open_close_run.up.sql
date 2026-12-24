-- One close run at a time per period. The application checks this before it
-- starts a run, but two starts at the same moment could both pass that check.
--
-- Pre-check (read-only); it must return no rows:
--   SELECT period_id, ARRAY_AGG(id ORDER BY id) AS runs FROM period_close_runs
--   WHERE status IN ('DRAFT', 'IN_PROGRESS') GROUP BY period_id HAVING COUNT(*) > 1;
-- Remedy, for every period it lists. Migrations run before the new release,
-- and earlier ones have no page for this; it keeps the newest run:
--   UPDATE period_close_runs r SET status = 'CANCELLED', updated_at = NOW()
--   WHERE r.status IN ('DRAFT', 'IN_PROGRESS') AND r.id < (SELECT MAX(n.id) FROM period_close_runs n
--     WHERE n.period_id = r.period_id AND n.status IN ('DRAFT', 'IN_PROGRESS'));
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
        RAISE EXCEPTION 'accounting periods with more than one open close run: %. Cancel all but one with the statement at the top of this migration, run migrate force 149, then migrate again', doubled;
    END IF;
END $$;

CREATE UNIQUE INDEX uq_period_close_runs_open ON period_close_runs (period_id) WHERE status IN ('DRAFT', 'IN_PROGRESS');
