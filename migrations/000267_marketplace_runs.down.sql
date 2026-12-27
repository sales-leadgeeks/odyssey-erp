CREATE TABLE connector_sync_runs (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    connection_id BIGINT NOT NULL REFERENCES connector_connections(id),
    sync_type VARCHAR(100) NOT NULL,
    status VARCHAR(50) NOT NULL,
    cursor_value VARCHAR(255),
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    error_message TEXT
);
CREATE INDEX idx_connector_sync_runs_company ON connector_sync_runs(company_id, connection_id);
