-- What the schedule of a project is calculated from: its working week, the day from which it counts, how long tasks take,
-- what waits for what, the milestone that tasks lead to, and when they really started and ended. The holidays are those of
-- the company (hr_holidays).
--
-- Nothing changes in existing rows. A date that is there stays: dates that somebody has entered are fixed, and the schedule
-- calculates those that are empty. Work that was done before has no day on which it was finished, and keeps its dates.
--
-- Roles that see projects see the schedule, and those that manage projects plan it. To put another baseline in the place of
-- the active one is a right of its own, which only administrators get; give it to whoever decides about that.
--
-- Locks, until the migration ends, which is as long as it takes to read projects and their tasks once and to build three
-- indexes: projects, project_tasks and project_milestones entirely. After 5 seconds of waiting it gives up and has changed
-- nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE projects
    ADD COLUMN work_days SMALLINT[] NOT NULL DEFAULT '{1,2,3,4,5}', -- 1 is Monday, as in hr_shifts
    ADD COLUMN plan_starts_on DATE, -- none: the first date of a task, or the day on which the project was created
    ADD CONSTRAINT projects_work_days_check CHECK (CARDINALITY(work_days) > 0 AND work_days <@ '{1,2,3,4,5,6,7}'),
    ADD CONSTRAINT projects_company_id_id_key UNIQUE (company_id, id);
ALTER TABLE project_milestones ADD CONSTRAINT project_milestones_project_id_id_key UNIQUE (project_id, id);
ALTER TABLE project_tasks
    ADD COLUMN duration_days INTEGER, -- working days
    ADD COLUMN milestone_id BIGINT,
    ADD COLUMN started_on DATE,
    ADD COLUMN finished_on DATE,
    ADD CONSTRAINT project_tasks_project_id_id_key UNIQUE (project_id, id),
    ADD CONSTRAINT project_tasks_milestone_fkey FOREIGN KEY (project_id, milestone_id) REFERENCES project_milestones (project_id, id),
    ADD CONSTRAINT project_tasks_duration_check CHECK (duration_days BETWEEN 1 AND 2000),
    -- The third follows from two of them.
    ADD CONSTRAINT project_tasks_two_of_three_check CHECK (duration_days IS NULL OR starts_on IS NULL OR ends_on IS NULL),
    ADD CONSTRAINT project_tasks_finished_check CHECK (finished_on IS NULL OR status IN ('DONE', 'CANCELLED')),
    ADD CONSTRAINT project_tasks_done_dates_check CHECK (finished_on >= started_on);
CREATE INDEX project_tasks_milestone ON project_tasks (milestone_id) WHERE milestone_id IS NOT NULL;

-- FS: after starts when before has ended. SS: after starts when before has started. FF: after ends when before has ended.
-- SF: after ends when before has started. Each so many working days later, or earlier when the lag is negative. The program
-- refuses circles, while it holds the row of the project.
CREATE TABLE project_task_dependencies (
    id          BIGSERIAL PRIMARY KEY,
    company_id  BIGINT NOT NULL,
    project_id  BIGINT NOT NULL,
    before_id   BIGINT NOT NULL,
    after_id    BIGINT NOT NULL,
    kind        TEXT NOT NULL CHECK (kind IN ('FS', 'SS', 'FF', 'SF')),
    lag_days    INTEGER NOT NULL DEFAULT 0 CHECK (lag_days BETWEEN -1000 AND 1000),
    created_by  BIGINT NOT NULL REFERENCES users (id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (company_id, project_id) REFERENCES projects (company_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, before_id) REFERENCES project_tasks (project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, after_id) REFERENCES project_tasks (project_id, id) ON DELETE CASCADE,
    CHECK (before_id <> after_id),
    UNIQUE (project_id, before_id, after_id, kind)
);
CREATE INDEX project_task_dependencies_after ON project_task_dependencies (project_id, after_id);

INSERT INTO permissions (name, description) VALUES
    ('projects.schedule.view', 'See the calculated schedule of projects'),
    ('projects.schedule.manage', 'Plan projects: durations, links, working days and baselines'),
    ('projects.schedule.override', 'Put another baseline in the place of the active one')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT DISTINCT held.role_id, added.id FROM role_permissions held
    JOIN permissions had ON had.id = held.permission_id
    JOIN permissions added ON added.name = 'projects.schedule.view' AND had.name IN ('projects.view', 'projects.manage')
        OR added.name = 'projects.schedule.manage' AND had.name = 'projects.manage'
ON CONFLICT DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name LIKE 'projects.schedule.%' ON CONFLICT DO NOTHING;
RESET lock_timeout;
