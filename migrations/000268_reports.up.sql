-- Reports that people put together themselves: what a company lets them show, and who may make them.
--
-- reporting_datasets, reporting_dataset_fields and report_runs were to describe the data of reports. No release has
-- written into them or read them: what a report can show is in the program (internal/reporting). If one of them has a
-- row, somebody put it there by hand, and this migration stops before it changes anything. Save it and empty the table.
--
-- Locks: these three tables, and for a moment companies and users, which they refer to. After 5 seconds of waiting the
-- migration gives up and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reporting_datasets) OR EXISTS (SELECT 1 FROM reporting_dataset_fields) OR EXISTS (SELECT 1 FROM report_runs) THEN
        RAISE EXCEPTION 'reporting_datasets, reporting_dataset_fields or report_runs has rows, although no release uses them: save them and empty the tables first';
    END IF;
END $$;
DROP TABLE report_runs;
DROP TABLE reporting_dataset_fields;
DROP TABLE reporting_datasets;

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
