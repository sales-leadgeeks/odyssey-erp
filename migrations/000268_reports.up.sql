-- Reports that people put together themselves: what a company lets them show, and who may make them.
--
-- reporting_datasets, reporting_dataset_fields and report_runs were to describe the data of reports. No release has
-- written into them or read them: what a report can show is in the program (internal/reporting). If one of them has a
-- row, somebody put it there by hand. The three are then kept as before_000268_datasets, before_000268_dataset_fields and
-- before_000268_runs, which nothing reads; look at them, and drop them when they are not needed. Otherwise they go.
--
-- Locks: these three tables, and for a moment companies and users, which they refer to. After 5 seconds of waiting the
-- migration gives up and has changed nothing. The version is then 268 and dirty: "migrate force" takes the last number
-- before 268 that is in migrations/, and "migrate up" goes on from there.
SET lock_timeout = '5s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reporting_datasets) OR EXISTS (SELECT 1 FROM reporting_dataset_fields) OR EXISTS (SELECT 1 FROM report_runs) THEN
        ALTER TABLE report_runs RENAME TO before_000268_runs;
        ALTER TABLE reporting_dataset_fields RENAME TO before_000268_dataset_fields;
        ALTER TABLE reporting_datasets RENAME TO before_000268_datasets;
    END IF;
END $$;
DROP TABLE IF EXISTS report_runs;
DROP TABLE IF EXISTS reporting_dataset_fields;
DROP TABLE IF EXISTS reporting_datasets;

-- What a company has decided about its reports. Without a row the defaults apply.
CREATE TABLE report_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    smallest_group INTEGER NOT NULL DEFAULT 5 CHECK (smallest_group BETWEEN 1 AND 100), -- of people that is shown by itself
    updated_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO permissions (name, description) VALUES
    ('report.run', 'Put reports together, look at them and take them as files, of the data that one may see'),
    ('report.settings.manage', 'Decide what the reports of the company show of people')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name IN ('report.run', 'report.settings.manage')
ON CONFLICT DO NOTHING;

RESET lock_timeout;
