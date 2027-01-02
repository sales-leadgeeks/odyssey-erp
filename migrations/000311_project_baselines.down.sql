-- All baselines are gone; the schedule itself stays. After 5 seconds of waiting for a lock it gives up and has changed
-- nothing.
SET lock_timeout = '5s';
DROP TABLE project_baseline_activations, project_baseline_milestones, project_baseline_tasks, project_baselines;
DROP FUNCTION refuse_baseline_change();
RESET lock_timeout;
