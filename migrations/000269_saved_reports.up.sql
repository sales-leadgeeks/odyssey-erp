-- Reports that are kept, for oneself or for the company, and what somebody has put on their dashboard.
SET lock_timeout = '5s';

CREATE TABLE saved_reports (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    owner_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    name TEXT NOT NULL CHECK (name = BTRIM(name) AND CHAR_LENGTH(name) BETWEEN 1 AND 120),
    shared BOOLEAN NOT NULL DEFAULT FALSE,
    version INTEGER NOT NULL DEFAULT 1 CHECK (version > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    removed_at TIMESTAMPTZ, -- what was sent out of it stays
    UNIQUE (id, company_id)
);
CREATE UNIQUE INDEX saved_reports_name ON saved_reports (company_id, owner_id, LOWER(name)) WHERE removed_at IS NULL;

-- What a report showed when it was saved. A change is a new version, and no version is changed.
CREATE TABLE saved_report_versions (
    report_id BIGINT NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    company_id BIGINT NOT NULL,
    definition JSONB NOT NULL CHECK (JSONB_TYPEOF(definition) = 'object'),
    created_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (report_id, version),
    FOREIGN KEY (report_id, company_id) REFERENCES saved_reports(id, company_id) ON DELETE CASCADE
);
ALTER TABLE saved_reports ADD CONSTRAINT saved_reports_version_fkey FOREIGN KEY (id, version) REFERENCES saved_report_versions(report_id, version) DEFERRABLE INITIALLY DEFERRED;

-- A saved report, or one that is only here, on the dashboard of a user: its first rows, or the total of a column.
CREATE TABLE dashboard_widgets (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    report_id BIGINT,
    definition JSONB CHECK (JSONB_TYPEOF(definition) = 'object'),
    total_of TEXT NOT NULL DEFAULT '', -- a column, or empty for rows
    place INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((report_id IS NULL) <> (definition IS NULL)),
    FOREIGN KEY (report_id, company_id) REFERENCES saved_reports(id, company_id) ON DELETE CASCADE
);
CREATE INDEX dashboard_widgets_user ON dashboard_widgets (company_id, user_id, place);

INSERT INTO permissions (name, description) VALUES ('report.share', 'Share reports with the company, and look after those that are shared')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'report.share'
ON CONFLICT DO NOTHING;

RESET lock_timeout;
