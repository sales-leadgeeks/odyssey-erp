-- One way to audit: audits of suppliers had a table of their own with a date and a score, and no page. Audits have pages,
-- a way from the plan to the report, and findings. So an audit can be about a supplier and have a score, and what is in the
-- other table becomes one. An audit that both have, by its number and its days, is one audit.
ALTER TABLE audits
    ADD COLUMN supplier_id BIGINT REFERENCES suppliers(id) ON DELETE RESTRICT,
    ADD COLUMN score NUMERIC(5,2) CHECK (score >= 0 AND score <= 100);
SELECT keep_numbers_finite('audits');
CREATE INDEX idx_audits_supplier ON audits (company_id, supplier_id) WHERE supplier_id IS NOT NULL;

INSERT INTO audits AS a (company_id, number, title, description, audit_type, status, standard, lead_auditor_id, planned_start, planned_end, actual_start, actual_end, report_number, created_by, created_at, updated_at, supplier_id, score)
SELECT s.company_id,
    -- A number that is empty, or that something else has, is replaced.
    CASE WHEN s.number <> '' AND s.nth = 1 AND NOT EXISTS (SELECT 1 FROM audits o WHERE o.company_id = s.company_id AND o.number = s.number AND NOT (o.audit_type = 'SUPPLIER' AND o.planned_start IS NOT DISTINCT FROM s.planned_date AND COALESCE(o.actual_end, o.actual_start) IS NOT DISTINCT FROM s.actual_date)) THEN s.number
        ELSE 'SA-' || s.id || '-' || LEFT(MD5(s.id || ' ' || s.created_at), 6) END,
    LEFT('Audit ' || p.name, 500), s.audit_type, 'SUPPLIER',
    CASE WHEN UPPER(TRIM(s.status)) IN ('PLANNED', 'IN_PROGRESS', 'COMPLETED', 'REPORTED', 'CLOSED') THEN UPPER(TRIM(s.status)) WHEN s.actual_date IS NULL THEN 'PLANNED' ELSE 'COMPLETED' END,
    s.standard, s.lead_auditor_id, s.planned_date, s.planned_date, s.actual_date, s.actual_date, s.report_number, s.created_by, s.created_at, s.updated_at, s.supplier_id,
    -- Nobody gave a score of nothing: that was the default.
    CASE WHEN s.score > 0 AND s.score <= 100 THEN ROUND(s.score::numeric, 2) END
FROM (SELECT x.*, TRIM(COALESCE(x.audit_number, '')) AS number, ROW_NUMBER() OVER (PARTITION BY x.company_id, TRIM(COALESCE(x.audit_number, '')) ORDER BY x.id) AS nth FROM supplier_audits x) s JOIN suppliers p ON p.id = s.supplier_id
ORDER BY s.id
ON CONFLICT (company_id, number) DO UPDATE SET supplier_id = EXCLUDED.supplier_id, score = EXCLUDED.score, updated_at = a.updated_at;
DROP TABLE supplier_audits;

-- Whether an objective is met depends on its kind: few defects are good, and a high yield is. What was measured last stands
-- in the measurements, and not in a second place as well.
ALTER TABLE quality_objectives ADD COLUMN lower_is_better BOOLEAN NOT NULL DEFAULT FALSE, DROP COLUMN current_value;
SELECT keep_numbers_finite('quality_objectives');
UPDATE quality_objectives SET lower_is_better = TRUE WHERE UPPER(TRIM(metric_type)) IN ('DPPM', 'COQ', 'CUSTOMER_COMPLAINTS');
UPDATE quality_objectives SET status = 'ACTIVE' WHERE status NOT IN ('ACTIVE', 'ACHIEVED', 'INACTIVE');
ALTER TABLE quality_objectives ADD CONSTRAINT chk_quality_objectives_status CHECK (status IN ('ACTIVE', 'ACHIEVED', 'INACTIVE'));
