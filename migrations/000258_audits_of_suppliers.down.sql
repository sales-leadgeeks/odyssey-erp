-- The audits stay, as they have findings, and the table of an earlier release gets those about suppliers as well. Applied
-- again, they are one by their number.
ALTER TABLE quality_objectives DROP CONSTRAINT chk_quality_objectives_status, DROP COLUMN lower_is_better, ADD COLUMN current_value DOUBLE PRECISION NOT NULL DEFAULT 0;
SELECT keep_numbers_finite('quality_objectives');
UPDATE quality_objectives o SET current_value = m.value FROM (SELECT DISTINCT ON (objective_id) objective_id, value FROM quality_objective_measurements ORDER BY objective_id, measurement_date DESC, id DESC) m WHERE m.objective_id = o.id;

CREATE TABLE supplier_audits (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    supplier_id BIGINT NOT NULL,
    audit_number VARCHAR(50),
    audit_type VARCHAR(30) NOT NULL DEFAULT 'INITIAL',
    status VARCHAR(30) NOT NULL DEFAULT 'PLANNED',
    standard VARCHAR(50),
    planned_date DATE,
    actual_date DATE,
    score DOUBLE PRECISION NOT NULL DEFAULT 0,
    lead_auditor_id BIGINT NOT NULL REFERENCES users(id),
    report_number VARCHAR(100),
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT fk_supplier_audits_supplier FOREIGN KEY (supplier_id) REFERENCES suppliers(id) ON DELETE RESTRICT
);
CREATE INDEX idx_supplier_audits_company ON supplier_audits (company_id, supplier_id);
SELECT keep_numbers_finite('supplier_audits');
INSERT INTO supplier_audits (company_id, supplier_id, audit_number, audit_type, status, standard, planned_date, actual_date, score, lead_auditor_id, report_number, created_by, created_at, updated_at)
SELECT company_id, supplier_id, number, CASE WHEN LENGTH(description) BETWEEN 1 AND 30 AND description = UPPER(description) THEN description ELSE 'INITIAL' END, status, standard, planned_start, COALESCE(actual_end, actual_start), COALESCE(score, 0), lead_auditor_id, report_number, created_by, created_at, updated_at
FROM audits WHERE supplier_id IS NOT NULL ORDER BY id;
ALTER TABLE audits DROP COLUMN supplier_id, DROP COLUMN score;
SELECT keep_numbers_finite('audits');
