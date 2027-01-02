-- The schedule of a project as it was on a day, to compare with later. A baseline never changes, nor does what was said
-- about it: the last row of project_baseline_activations says which one is active, and why it took the place of another. So
-- there is never more than one, and a project that has baselines is not deleted.
--
-- New tables only. Those that they refer to are locked against changes for a moment (SHARE ROW EXCLUSIVE). After 5 seconds
-- of waiting the migration gives up and has changed nothing; run "migrate force" with the version before and then the
-- migration again.
SET lock_timeout = '5s';
CREATE TABLE project_baselines (
    id          BIGSERIAL PRIMARY KEY,
    company_id  BIGINT NOT NULL,
    project_id  BIGINT NOT NULL,
    number      INTEGER NOT NULL CHECK (number > 0),
    name        TEXT NOT NULL CHECK (BTRIM(name) <> ''),
    counted_from DATE NOT NULL, -- with this, work_days and holidays it was calculated
    ends_on     DATE NOT NULL,
    work_days   SMALLINT[] NOT NULL,
    holidays    DATE[] NOT NULL, -- from counted_from to ends_on
    taken_by    BIGINT NOT NULL REFERENCES users (id),
    taken_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (company_id, project_id) REFERENCES projects (company_id, id),
    UNIQUE (project_id, number),
    UNIQUE (company_id, project_id, id)
);
CREATE TABLE project_baseline_tasks (
    company_id      BIGINT NOT NULL,
    project_id      BIGINT NOT NULL,
    baseline_id     BIGINT NOT NULL,
    task_id         BIGINT NOT NULL,
    code            TEXT NOT NULL,
    name            TEXT NOT NULL,
    starts_on       DATE NOT NULL,
    ends_on         DATE NOT NULL,
    duration_days   INTEGER NOT NULL,
    float_days      INTEGER, -- none for work that was done
    critical        BOOLEAN NOT NULL,
    PRIMARY KEY (baseline_id, task_id),
    FOREIGN KEY (company_id, project_id, baseline_id) REFERENCES project_baselines (company_id, project_id, id),
    FOREIGN KEY (project_id, task_id) REFERENCES project_tasks (project_id, id)
);
CREATE TABLE project_baseline_milestones (
    company_id      BIGINT NOT NULL,
    project_id      BIGINT NOT NULL,
    baseline_id     BIGINT NOT NULL,
    milestone_id    BIGINT NOT NULL,
    name            TEXT NOT NULL,
    due_on          DATE,
    expected_on     DATE, -- the last end of its tasks
    PRIMARY KEY (baseline_id, milestone_id),
    FOREIGN KEY (company_id, project_id, baseline_id) REFERENCES project_baselines (company_id, project_id, id),
    FOREIGN KEY (project_id, milestone_id) REFERENCES project_milestones (project_id, id)
);
CREATE TABLE project_baseline_activations (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL,
    project_id      BIGINT NOT NULL,
    baseline_id     BIGINT NOT NULL,
    replaces_id     BIGINT, -- none for the first of a project
    reason          TEXT NOT NULL DEFAULT '',
    activated_by    BIGINT NOT NULL REFERENCES users (id),
    activated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (company_id, project_id, baseline_id) REFERENCES project_baselines (company_id, project_id, id),
    FOREIGN KEY (company_id, project_id, replaces_id) REFERENCES project_baselines (company_id, project_id, id),
    CHECK (replaces_id IS NULL OR BTRIM(reason) <> '' AND replaces_id <> baseline_id)
);
CREATE UNIQUE INDEX project_baseline_activations_first ON project_baseline_activations (project_id) WHERE replaces_id IS NULL;
CREATE INDEX project_baseline_activations_project ON project_baseline_activations (project_id, id DESC);

CREATE FUNCTION refuse_baseline_change() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% never changes', TG_TABLE_NAME USING ERRCODE = 'restrict_violation';
END $$;
CREATE TRIGGER never_changes BEFORE UPDATE OR DELETE ON project_baselines FOR EACH ROW EXECUTE FUNCTION refuse_baseline_change();
CREATE TRIGGER never_changes BEFORE UPDATE OR DELETE ON project_baseline_tasks FOR EACH ROW EXECUTE FUNCTION refuse_baseline_change();
CREATE TRIGGER never_changes BEFORE UPDATE OR DELETE ON project_baseline_milestones FOR EACH ROW EXECUTE FUNCTION refuse_baseline_change();
CREATE TRIGGER never_changes BEFORE UPDATE OR DELETE ON project_baseline_activations FOR EACH ROW EXECUTE FUNCTION refuse_baseline_change();
RESET lock_timeout;
