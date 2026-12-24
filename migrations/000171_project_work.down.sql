-- Loses the dates, people and estimates of tasks, the rates of members, and who decided
-- about hours.
SET lock_timeout = '5s';
DELETE FROM role_permissions WHERE permission_id = (SELECT id FROM permissions WHERE name = 'projects.time');
DELETE FROM permissions WHERE name = 'projects.time';
DROP INDEX idx_timesheets_project;
DROP INDEX idx_timesheets_person;
ALTER TABLE timesheets DROP COLUMN decision_note, DROP COLUMN decided_at, DROP COLUMN decided_by;
ALTER TABLE project_milestones DROP CONSTRAINT project_milestones_status_check;
ALTER TABLE project_members DROP CONSTRAINT project_members_rate_check, DROP COLUMN billable_rate;
ALTER TABLE project_tasks
    DROP CONSTRAINT project_tasks_estimate_check,
    DROP CONSTRAINT project_tasks_dates_check,
    DROP COLUMN estimated_hours, DROP COLUMN ends_on, DROP COLUMN starts_on, DROP COLUMN assignee_id;
RESET lock_timeout;
