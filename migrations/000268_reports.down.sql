-- The tables as migrations 000112 and 000113 made them.
SET lock_timeout = '5s';

DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name IN ('report.run', 'report.settings.manage'));
DELETE FROM permissions WHERE name IN ('report.run', 'report.settings.manage');
DROP TABLE report_settings;

CREATE TABLE reporting_datasets (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    company_id BIGINT NOT NULL REFERENCES companies(id),
    version INT NOT NULL DEFAULT 1,
    key VARCHAR(255) NOT NULL,
    business_owner BIGINT REFERENCES users(id),
    technical_owner BIGINT REFERENCES users(id),
    status VARCHAR(50) NOT NULL DEFAULT 'DRAFT',
    description TEXT,
    grain VARCHAR(255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(company_id, key, version)
);
CREATE TABLE reporting_dataset_fields (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    dataset_id UUID NOT NULL REFERENCES reporting_datasets(id) ON DELETE CASCADE,
    field_name VARCHAR(255) NOT NULL,
    field_type VARCHAR(50) NOT NULL,
    classification VARCHAR(50) NOT NULL DEFAULT 'PUBLIC',
    is_dimension BOOLEAN NOT NULL DEFAULT false,
    is_measure BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(dataset_id, field_name)
);
CREATE TABLE report_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    company_id BIGINT NOT NULL REFERENCES companies(id),
    dataset_id UUID NOT NULL REFERENCES reporting_datasets(id),
    actor_id BIGINT NOT NULL REFERENCES users(id),
    status VARCHAR(50) NOT NULL DEFAULT 'QUEUED',
    row_count INT,
    error_message TEXT,
    executed_sql TEXT,
    execution_time_ms INT,
    query_cost_estimate INT,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

RESET lock_timeout;
