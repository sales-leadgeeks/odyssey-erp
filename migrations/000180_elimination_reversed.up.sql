-- An elimination that was posted can be taken back.
--
-- Locks: none that anybody notices.
ALTER TYPE elimination_run_status ADD VALUE IF NOT EXISTS 'REVERSED';
