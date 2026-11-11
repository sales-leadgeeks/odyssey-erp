-- 000143 down: drop every constraint 000143 added. The data fix in up is
-- not reverted: the rows it rewrote (ncrs severity/category/source_type '',
-- capas source_type '', qms_inspections status PENDING/RELEASED) keep their
-- canonical values, because the old values carried no information to restore.

ALTER TABLE customer_complaints DROP CONSTRAINT IF EXISTS chk_customer_complaints_status;
ALTER TABLE qms_inspections DROP CONSTRAINT IF EXISTS chk_qms_inspections_status;
ALTER TABLE ncr_dispositions DROP CONSTRAINT IF EXISTS chk_ncr_dispositions_type;

ALTER TABLE supplier_audits DROP CONSTRAINT IF EXISTS fk_supplier_audits_supplier;

ALTER TABLE supplier_quality
    DROP CONSTRAINT IF EXISTS fk_supplier_quality_supplier,
    DROP CONSTRAINT IF EXISTS chk_supplier_quality_rating,
    DROP CONSTRAINT IF EXISTS chk_supplier_quality_status;

ALTER TABLE audits
    DROP CONSTRAINT IF EXISTS chk_audits_planned_dates,
    DROP CONSTRAINT IF EXISTS chk_audits_status;

ALTER TABLE capas
    DROP CONSTRAINT IF EXISTS chk_capas_status,
    DROP CONSTRAINT IF EXISTS chk_capas_source_type;

ALTER TABLE ncrs
    DROP CONSTRAINT IF EXISTS chk_ncrs_source_type,
    DROP CONSTRAINT IF EXISTS chk_ncrs_severity,
    DROP CONSTRAINT IF EXISTS chk_ncrs_status;
