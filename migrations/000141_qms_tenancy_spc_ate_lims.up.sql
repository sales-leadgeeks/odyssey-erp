-- 000141: company on ATE test results and company foreign keys for SPC, ATE
-- and LIMS.
--
-- qms_ate_test_results had no company_id: a result was tied to its company
-- only through its equipment, and the result route trusted whatever
-- equipment id the body named. The column is backfilled from the equipment
-- (qms_ate_integrations.company_id); equipment_id is NOT NULL with a foreign
-- key (000091), so every row has an equipment and the backfill leaves no
-- NULL. A defensive check raises if one remains anyway.
--
-- qms_spc_charts, qms_ate_integrations and qms_lab_samples carry a
-- company_id without a foreign key to companies. They get one here.
--
-- Pre-check: if any of those rows names a company id that does not exist,
-- the migration raises before changing anything. The finder queries are in
-- docs/operations/qms-cmms-audit-data-checks.md.

DO $$
DECLARE
    total   bigint := 0;
    details text   := '';
    rec     record;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('qms_spc_charts.company_id',       (SELECT COUNT(*) FROM qms_spc_charts x WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id))),
            ('qms_ate_integrations.company_id', (SELECT COUNT(*) FROM qms_ate_integrations x WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id))),
            ('qms_lab_samples.company_id',      (SELECT COUNT(*) FROM qms_lab_samples x WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id)))
        ) AS v(ref, n)
    LOOP
        IF rec.n > 0 THEN
            total   := total + rec.n;
            details := details || format('%s=%s ', rec.ref, rec.n);
        END IF;
    END LOOP;

    IF total > 0 THEN
        RAISE EXCEPTION 'qms: % rows name an unknown company, see docs/operations/qms-cmms-audit-data-checks.md', total
            USING DETAIL = trim(details);
    END IF;
END
$$;

-- ATE test results: company from the equipment.
ALTER TABLE qms_ate_test_results ADD COLUMN company_id BIGINT;

DO $$
DECLARE
    n bigint;
BEGIN
    UPDATE qms_ate_test_results r
    SET company_id = i.company_id
    FROM qms_ate_integrations i
    WHERE i.id = r.equipment_id AND r.company_id IS NULL;
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms: backfilled company_id on % ATE test results', n;

    SELECT COUNT(*) INTO n FROM qms_ate_test_results WHERE company_id IS NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'qms: % ATE test results have no company after the backfill, see docs/operations/qms-cmms-audit-data-checks.md', n;
    END IF;
END
$$;

ALTER TABLE qms_ate_test_results ALTER COLUMN company_id SET NOT NULL;
ALTER TABLE qms_ate_test_results ADD CONSTRAINT fk_qms_ate_test_results_company
    FOREIGN KEY (company_id) REFERENCES companies (id);
CREATE INDEX idx_qms_ate_test_results_company_equipment_tested
    ON qms_ate_test_results (company_id, equipment_id, tested_at DESC);

-- Company foreign keys on the SPC, ATE and LIMS parents.
ALTER TABLE qms_spc_charts ADD CONSTRAINT fk_qms_spc_charts_company
    FOREIGN KEY (company_id) REFERENCES companies (id);
ALTER TABLE qms_ate_integrations ADD CONSTRAINT fk_qms_ate_integrations_company
    FOREIGN KEY (company_id) REFERENCES companies (id);
ALTER TABLE qms_lab_samples ADD CONSTRAINT fk_qms_lab_samples_company
    FOREIGN KEY (company_id) REFERENCES companies (id);
