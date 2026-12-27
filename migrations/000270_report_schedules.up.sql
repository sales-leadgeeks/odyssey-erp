-- Reports that are sent by themselves: when, to whom, what became of it, and the files.
SET lock_timeout = '5s';

ALTER TABLE report_settings
    ADD COLUMN names_leave BOOLEAN NOT NULL DEFAULT FALSE, -- files that name people are attached to emails and put in connected storage
    ADD COLUMN keep_files_days INTEGER NOT NULL DEFAULT 30 CHECK (keep_files_days BETWEEN 1 AND 366);

ALTER TABLE connector_connections ADD CONSTRAINT connector_connections_id_company_key UNIQUE (id, company_id);

CREATE TABLE saved_report_schedules (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    report_id BIGINT NOT NULL,
    owner_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT, -- with whose rights the file is made
    every TEXT NOT NULL CHECK (every IN ('DAY', 'WEEK', 'MONTH')),
    weekday INTEGER CHECK (weekday BETWEEN 0 AND 6), -- 0 is Sunday
    month_day INTEGER CHECK (month_day BETWEEN 1 AND 31), -- the last day of a month that has fewer
    runs_at TIME NOT NULL,
    format TEXT NOT NULL CHECK (format IN ('CSV', 'XLSX')),
    by_email BOOLEAN NOT NULL DEFAULT FALSE,
    connection_id BIGINT, -- of the kind that keeps files
    active BOOLEAN NOT NULL DEFAULT TRUE,
    stopped TEXT NOT NULL DEFAULT '', -- why the program stopped it
    last_slot TIMESTAMPTZ NOT NULL DEFAULT NOW(), -- the last time in the timetable that was looked after
    version INTEGER NOT NULL DEFAULT 1, -- counts the changes that people make
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((every = 'WEEK') = (weekday IS NOT NULL) AND (every = 'MONTH') = (month_day IS NOT NULL)),
    CHECK (stopped = '' OR NOT active),
    UNIQUE (id, company_id),
    FOREIGN KEY (report_id, company_id) REFERENCES saved_reports(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE RESTRICT
);
CREATE INDEX saved_report_schedules_report ON saved_report_schedules (report_id);

CREATE TABLE saved_report_recipients (
    schedule_id BIGINT NOT NULL,
    company_id BIGINT NOT NULL,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (schedule_id, user_id),
    FOREIGN KEY (schedule_id, company_id) REFERENCES saved_report_schedules(id, company_id) ON DELETE CASCADE
);

-- One run for each time of a timetable, whichever worker comes first.
CREATE TABLE saved_report_runs (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    schedule_id BIGINT NOT NULL,
    report_id BIGINT NOT NULL,
    version INTEGER NOT NULL,
    report_name TEXT NOT NULL DEFAULT '', -- at that time: whoever got it does not hear what it is called later
    slot TIMESTAMPTZ NOT NULL,
    asked_by BIGINT REFERENCES users(id) ON DELETE SET NULL, -- somebody who did not wait for the time
    status TEXT NOT NULL DEFAULT 'WAITING' CHECK (status IN ('WAITING', 'RUNNING', 'DONE', 'FAILED')),
    problem TEXT NOT NULL DEFAULT '',
    tries INTEGER NOT NULL DEFAULT 0,
    row_count INTEGER,
    period_from DATE,
    period_until DATE,
    file_name TEXT NOT NULL DEFAULT '',
    file_size BIGINT,
    started_at TIMESTAMPTZ,
    ended_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (schedule_id, slot),
    UNIQUE (id, company_id),
    FOREIGN KEY (schedule_id, company_id) REFERENCES saved_report_schedules(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (report_id, version) REFERENCES saved_report_versions(report_id, version) ON DELETE CASCADE
);
CREATE INDEX saved_report_runs_open ON saved_report_runs (company_id, id) WHERE status IN ('WAITING', 'RUNNING');

-- The file of a run, until the company no longer keeps it. A dataset can have rows that take another permission; there is
-- then a file without them for those who do not have it.
CREATE TABLE saved_report_files (
    run_id BIGINT NOT NULL,
    company_id BIGINT NOT NULL,
    partly BOOLEAN NOT NULL DEFAULT FALSE, -- without these rows
    row_count INTEGER NOT NULL DEFAULT 0,
    content BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (run_id, partly),
    FOREIGN KEY (run_id, company_id) REFERENCES saved_report_runs(id, company_id) ON DELETE CASCADE
);
CREATE INDEX saved_report_files_age ON saved_report_files (company_id, created_at);

-- What became of a run for somebody, or for a connection. Each is done once.
CREATE TABLE saved_report_deliveries (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL,
    run_id BIGINT NOT NULL,
    user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
    connection_id BIGINT,
    status TEXT NOT NULL DEFAULT 'WAITING' CHECK (status IN ('WAITING', 'SENDING', 'SENT', 'REFUSED', 'FAILED')),
    emailed TEXT NOT NULL DEFAULT '' CHECK (emailed IN ('', 'FILE', 'LINK')),
    detail TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((user_id IS NULL) <> (connection_id IS NULL)),
    FOREIGN KEY (run_id, company_id) REFERENCES saved_report_runs(id, company_id) ON DELETE CASCADE,
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX saved_report_deliveries_user ON saved_report_deliveries (run_id, user_id) WHERE user_id IS NOT NULL;
CREATE UNIQUE INDEX saved_report_deliveries_connection ON saved_report_deliveries (run_id, connection_id) WHERE connection_id IS NOT NULL;

INSERT INTO permissions (name, description) VALUES ('report.schedule.manage', 'Send reports to people and to connected storage by a timetable')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'report.schedule.manage'
ON CONFLICT DO NOTHING;

RESET lock_timeout;
