-- 000139 down: intentionally a no-op.
--
-- The up migration only seeds next_due_meter on meter-based PM schedules.
-- The seeded values are indistinguishable from values the service writes on
-- create or advances on run-due, so they cannot be reverted safely; the
-- column and its NULL-ability are unchanged, so nothing needs undoing.
SELECT 1;
