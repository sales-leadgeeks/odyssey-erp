-- Dates that were entered stay, the calculated ones are gone with what they were calculated from: durations, links, the
-- working week, the milestone of each task, and the days on which work really started and ended. After 5 seconds of waiting
-- for a lock it gives up and has changed nothing.
SET lock_timeout = '5s';
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name IN ('projects.schedule.view', 'projects.schedule.manage', 'projects.schedule.override'));
DELETE FROM permissions WHERE name IN ('projects.schedule.view', 'projects.schedule.manage', 'projects.schedule.override');
DROP TABLE project_task_dependencies;
ALTER TABLE project_tasks
    DROP CONSTRAINT project_tasks_done_dates_check,
    DROP CONSTRAINT project_tasks_finished_check,
    DROP CONSTRAINT project_tasks_two_of_three_check,
    DROP COLUMN duration_days, DROP COLUMN milestone_id, DROP COLUMN started_on, DROP COLUMN finished_on,
    DROP CONSTRAINT project_tasks_project_id_id_key;
ALTER TABLE project_milestones DROP CONSTRAINT project_milestones_project_id_id_key;
ALTER TABLE projects DROP CONSTRAINT projects_company_id_id_key, DROP COLUMN work_days, DROP COLUMN plan_starts_on;
RESET lock_timeout;
