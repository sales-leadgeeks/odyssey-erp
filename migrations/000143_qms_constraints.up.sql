-- 000143: CHECK constraints on the QMS status, severity, source and
-- disposition columns, a quality-rating range, an audit date order, and
-- supplier foreign keys on supplier_quality and supplier_audits.
--
-- The vocabularies are the ones the Go code writes (internal/qms/domain.go):
-- NCRSourceTypes and CAPASourceTypes (checked in Go by Validate since the
-- previous commit), DispositionTypes, and the status constants. The MRP
-- outbox payloads send INSPECTION (mrp.ncr.requested) and NCR
-- (mrp.capa.requested), so no MRP literal is in either source list.
-- qms_holds is not touched here: 000144 owns its constraints.
--
-- suppliers.company_id is nullable and suppliers has no (company_id, id)
-- unique key, so the supplier foreign keys are single-column, matching the
-- other suppliers(id) references (ON DELETE RESTRICT).
--
-- Data fix, before the pre-check: rows that older code paths wrote with a
-- value that has one safe canonical mapping are rewritten, and each count is
-- logged with RAISE NOTICE. Down does not revert these UPDATEs.
--   - ncrs.severity '' -> 'MAJOR' and ncrs.category '' -> 'MATERIAL': the
--     mrp.ncr.requested payload (internal/mrp/handler.go) carried no
--     severity or category, so CreateNCR stored ''. These are the 000083
--     column defaults and the values CreateNCR now defaults to.
--   - ncrs.source_type '' and capas.source_type '' -> 'INTERNAL': the 000083
--     column default.
--   - qms_inspections.status 'PENDING' -> 'PLANNED' and 'RELEASED' ->
--     'CLOSED': rows copied from mrp_inspections by the old cutover script
--     kept the MRP vocabulary; scripts/migrations/mrpquality maps the same
--     way. QMS code never wrote either value.
-- Values without a safe mapping (for example a supplier_quality.status of
-- 'OPEN' or a free-text disposition_type) are left for the pre-check; the
-- finder doc gives the remediation for each.
--
-- Pre-check: every constraint is counted first, in one block, before any
-- ALTER TABLE. If any existing row would violate one, the migration raises
-- with the counts and the finder-doc section names and applies nothing. The
-- finder queries are in docs/operations/qms-cmms-audit-data-checks.md,
-- section "QMS values outside the 000143 constraints".

DO $$
DECLARE
    n bigint;
BEGIN
    UPDATE ncrs SET severity = 'MAJOR' WHERE severity = '';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: ncrs.severity '''' -> MAJOR on % rows', n;

    UPDATE ncrs SET category = 'MATERIAL' WHERE category = '';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: ncrs.category '''' -> MATERIAL on % rows', n;

    UPDATE ncrs SET source_type = 'INTERNAL' WHERE source_type = '';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: ncrs.source_type '''' -> INTERNAL on % rows', n;

    UPDATE capas SET source_type = 'INTERNAL' WHERE source_type = '';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: capas.source_type '''' -> INTERNAL on % rows', n;

    UPDATE qms_inspections SET status = 'PLANNED' WHERE status = 'PENDING';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: qms_inspections.status PENDING -> PLANNED on % rows', n;

    UPDATE qms_inspections SET status = 'CLOSED' WHERE status = 'RELEASED';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms 000143: qms_inspections.status RELEASED -> CLOSED on % rows', n;
END
$$;

DO $$
DECLARE
    total   bigint := 0;
    details text   := '';
    rec     record;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('ncrs.status',                    (SELECT COUNT(*) FROM ncrs WHERE status NOT IN ('OPEN', 'UNDER_REVIEW', 'DISPOSITIONED', 'CLOSED', 'CANCELLED'))),
            ('ncrs.severity',                  (SELECT COUNT(*) FROM ncrs WHERE severity NOT IN ('MINOR', 'MAJOR', 'CRITICAL'))),
            ('ncrs.source_type',               (SELECT COUNT(*) FROM ncrs WHERE source_type NOT IN ('INTERNAL', 'SUPPLIER', 'CUSTOMER', 'AUDIT', 'PRODUCTION', 'INSPECTION'))),
            ('capas.source_type',              (SELECT COUNT(*) FROM capas WHERE source_type NOT IN ('NCR', 'AUDIT', 'CUSTOMER_COMPLAINT', 'REGULATORY', 'INTERNAL'))),
            ('capas.status',                   (SELECT COUNT(*) FROM capas WHERE status NOT IN ('OPEN', 'IN_PROGRESS', 'VERIFYING', 'EFFECTIVE', 'CLOSED'))),
            ('audits.status',                  (SELECT COUNT(*) FROM audits WHERE status NOT IN ('PLANNED', 'IN_PROGRESS', 'COMPLETED', 'REPORTED', 'CLOSED'))),
            ('audits.planned_dates',           (SELECT COUNT(*) FROM audits WHERE planned_end < planned_start)),
            ('supplier_quality.status',        (SELECT COUNT(*) FROM supplier_quality WHERE status NOT IN ('APPROVED', 'CONDITIONAL', 'REJECTED', 'ON_HOLD'))),
            ('supplier_quality.quality_rating',(SELECT COUNT(*) FROM supplier_quality WHERE NOT (quality_rating BETWEEN 0 AND 100))),
            ('supplier_quality.supplier_id',   (SELECT COUNT(*) FROM supplier_quality x WHERE NOT EXISTS (SELECT 1 FROM suppliers s WHERE s.id = x.supplier_id))),
            ('supplier_audits.supplier_id',    (SELECT COUNT(*) FROM supplier_audits x WHERE NOT EXISTS (SELECT 1 FROM suppliers s WHERE s.id = x.supplier_id))),
            ('ncr_dispositions.disposition_type', (SELECT COUNT(*) FROM ncr_dispositions WHERE disposition_type NOT IN ('REWORK', 'REPAIR', 'USE_AS_IS', 'SCRAP', 'RETURN_TO_SUPPLIER'))),
            ('qms_inspections.status',         (SELECT COUNT(*) FROM qms_inspections WHERE status NOT IN ('PLANNED', 'IN_PROGRESS', 'PASSED', 'FAILED', 'HOLD', 'CLOSED'))),
            ('customer_complaints.status',     (SELECT COUNT(*) FROM customer_complaints WHERE status NOT IN ('RECEIVED', 'TRIAGED', 'INVESTIGATING', 'RESPONDED', 'CLOSED')))
        ) AS v(ref, n)
    LOOP
        IF rec.n > 0 THEN
            total   := total + rec.n;
            details := details || format('%s=%s ', rec.ref, rec.n);
        END IF;
    END LOOP;

    IF total > 0 THEN
        RAISE EXCEPTION 'qms: % rows violate the 000143 constraints, see docs/operations/qms-cmms-audit-data-checks.md section "QMS values outside the 000143 constraints"', total
            USING DETAIL = trim(details);
    END IF;
END
$$;

ALTER TABLE ncrs
    ADD CONSTRAINT chk_ncrs_status
        CHECK (status IN ('OPEN', 'UNDER_REVIEW', 'DISPOSITIONED', 'CLOSED', 'CANCELLED')),
    ADD CONSTRAINT chk_ncrs_severity
        CHECK (severity IN ('MINOR', 'MAJOR', 'CRITICAL')),
    ADD CONSTRAINT chk_ncrs_source_type
        CHECK (source_type IN ('INTERNAL', 'SUPPLIER', 'CUSTOMER', 'AUDIT', 'PRODUCTION', 'INSPECTION'));

ALTER TABLE capas
    ADD CONSTRAINT chk_capas_source_type
        CHECK (source_type IN ('NCR', 'AUDIT', 'CUSTOMER_COMPLAINT', 'REGULATORY', 'INTERNAL')),
    ADD CONSTRAINT chk_capas_status
        CHECK (status IN ('OPEN', 'IN_PROGRESS', 'VERIFYING', 'EFFECTIVE', 'CLOSED'));

ALTER TABLE audits
    ADD CONSTRAINT chk_audits_status
        CHECK (status IN ('PLANNED', 'IN_PROGRESS', 'COMPLETED', 'REPORTED', 'CLOSED')),
    ADD CONSTRAINT chk_audits_planned_dates
        CHECK (planned_end IS NULL OR planned_start IS NULL OR planned_end >= planned_start);

ALTER TABLE supplier_quality
    ADD CONSTRAINT chk_supplier_quality_status
        CHECK (status IN ('APPROVED', 'CONDITIONAL', 'REJECTED', 'ON_HOLD')),
    ADD CONSTRAINT chk_supplier_quality_rating
        CHECK (quality_rating BETWEEN 0 AND 100),
    ADD CONSTRAINT fk_supplier_quality_supplier
        FOREIGN KEY (supplier_id) REFERENCES suppliers (id) ON DELETE RESTRICT;

ALTER TABLE supplier_audits
    ADD CONSTRAINT fk_supplier_audits_supplier
        FOREIGN KEY (supplier_id) REFERENCES suppliers (id) ON DELETE RESTRICT;

ALTER TABLE ncr_dispositions
    ADD CONSTRAINT chk_ncr_dispositions_type
        CHECK (disposition_type IN ('REWORK', 'REPAIR', 'USE_AS_IS', 'SCRAP', 'RETURN_TO_SUPPLIER'));

ALTER TABLE qms_inspections
    ADD CONSTRAINT chk_qms_inspections_status
        CHECK (status IN ('PLANNED', 'IN_PROGRESS', 'PASSED', 'FAILED', 'HOLD', 'CLOSED'));

ALTER TABLE customer_complaints
    ADD CONSTRAINT chk_customer_complaints_status
        CHECK (status IN ('RECEIVED', 'TRIAGED', 'INVESTIGATING', 'RESPONDED', 'CLOSED'));
