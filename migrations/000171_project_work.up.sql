-- Plan and book work on projects: dates, people and an estimate for tasks, the rate of a
-- member, and who decided about hours.
--
-- Read-only checks before an upgrade. Milestones with a status that means nothing here
-- stay, but have to be corrected before they change again:
--   SELECT id, project_id, name, status FROM project_milestones WHERE status NOT IN ('PENDING','COMPLETED','CANCELLED');
-- Hours that were booked with a rate of zero were worth nothing when they were approved:
--   SELECT id, project_id, employee_id, work_date, hours FROM timesheets WHERE billable AND billable_rate = 0 AND status IN ('APPROVED','LOCKED');
--
-- Managers who never worked in the company of the project. Nobody decides about hours
-- there until another manager is chosen on its page:
--   SELECT p.id, p.code, p.manager_id FROM projects p WHERE p.manager_id IS NOT NULL AND NOT EXISTS
--     (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = p.manager_id AND a.company_id = p.company_id);
--
-- projects.time lets somebody book their own hours. Roles that could do it so far, with
-- projects.manage, get it; give it to the roles of those who only work on projects.
--
-- Locks: timesheets while two indexes are built, then the project tables and users for a
-- moment. After 5 seconds of waiting the migration
-- gives up and has changed nothing; run "migrate force 170" and then the migration again.
SET lock_timeout = '5s';
CREATE INDEX idx_timesheets_person ON timesheets (employee_id, work_date DESC, id DESC);
CREATE INDEX idx_timesheets_project ON timesheets (project_id, status);
ALTER TABLE project_tasks
    ADD COLUMN assignee_id BIGINT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN starts_on DATE,
    ADD COLUMN ends_on DATE,
    ADD COLUMN estimated_hours NUMERIC(10,2),
    ADD CONSTRAINT project_tasks_dates_check CHECK (ends_on >= starts_on),
    ADD CONSTRAINT project_tasks_estimate_check CHECK (estimated_hours >= 0 AND estimated_hours <> 'NaN');
ALTER TABLE project_members
    ADD COLUMN billable_rate NUMERIC(20,6) NOT NULL DEFAULT 0,
    ADD CONSTRAINT project_members_rate_check CHECK (billable_rate >= 0 AND billable_rate <> 'NaN');
ALTER TABLE project_milestones
    ADD CONSTRAINT project_milestones_status_check CHECK (status IN ('PENDING','COMPLETED','CANCELLED')) NOT VALID;
ALTER TABLE timesheets
    ADD COLUMN decided_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN decided_at TIMESTAMPTZ,
    ADD COLUMN decision_note TEXT;
-- The manager of a project is a member of it.
INSERT INTO project_members (project_id, user_id)
SELECT p.id, p.manager_id FROM projects p WHERE EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = p.manager_id AND a.company_id = p.company_id)
ON CONFLICT DO NOTHING;

INSERT INTO permissions (name, description) VALUES ('projects.time', 'Book own hours on projects') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT held.role_id, added.id FROM permissions added
    JOIN permissions manage ON manage.name = 'projects.manage'
    JOIN role_permissions held ON held.permission_id = manage.id
WHERE added.name = 'projects.time' ON CONFLICT DO NOTHING;
RESET lock_timeout;
