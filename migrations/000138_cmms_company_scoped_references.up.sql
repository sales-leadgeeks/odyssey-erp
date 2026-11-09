-- 000138: composite company foreign keys for CMMS references.
--
-- A work order, asset, location, PM schedule, IoT sensor or predictive alert
-- could point at an asset, location, parent or task template of another
-- company: the single-column foreign keys only check that the id exists. The
-- service now resolves every reference within the creating company; these
-- constraints make the database refuse the rest. Each referenced table gets a
-- UNIQUE (company_id, id) as the composite key target, and each reference gets
-- a (company_id, ref_id) foreign key. MATCH SIMPLE (the default) skips rows
-- whose nullable reference is NULL. The existing single-column foreign keys
-- stay. Each composite key repeats its single-column key's ON DELETE action:
-- cmms_iot_sensors.asset_id and cmms_predictive_alerts.asset_id are ON DELETE
-- CASCADE (000094), so their composite keys cascade too; the rest are NO
-- ACTION on both. Mixing CASCADE with NO ACTION on one column would make an
-- asset delete depend on the order the FK triggers fire, which follows their
-- OID-derived names, and fail with 23503 on some databases.
--
-- meter_readings, work_order_tasks, work_order_spare_parts and
-- cmms_iot_readings have no company_id; queries scope them through their
-- parent, so they get no constraint here.
--
-- Pre-check: if any existing row already violates one of the new keys, the
-- migration raises before changing anything. The finder queries are in
-- docs/operations/qms-cmms-audit-data-checks.md.

DO $$
DECLARE
    total   bigint := 0;
    details text   := '';
    rec     record;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('work_orders.asset_id',            (SELECT COUNT(*) FROM work_orders x JOIN assets r ON r.id = x.asset_id WHERE r.company_id <> x.company_id)),
            ('work_orders.location_id',         (SELECT COUNT(*) FROM work_orders x JOIN locations r ON r.id = x.location_id WHERE r.company_id <> x.company_id)),
            ('assets.location_id',              (SELECT COUNT(*) FROM assets x JOIN locations r ON r.id = x.location_id WHERE r.company_id <> x.company_id)),
            ('assets.parent_id',                (SELECT COUNT(*) FROM assets x JOIN assets r ON r.id = x.parent_id WHERE r.company_id <> x.company_id)),
            ('locations.parent_id',             (SELECT COUNT(*) FROM locations x JOIN locations r ON r.id = x.parent_id WHERE r.company_id <> x.company_id)),
            ('pm_schedules.asset_id',           (SELECT COUNT(*) FROM pm_schedules x JOIN assets r ON r.id = x.asset_id WHERE r.company_id <> x.company_id)),
            ('pm_schedules.task_template_id',   (SELECT COUNT(*) FROM pm_schedules x JOIN task_templates r ON r.id = x.task_template_id WHERE r.company_id <> x.company_id)),
            ('cmms_iot_sensors.asset_id',       (SELECT COUNT(*) FROM cmms_iot_sensors x JOIN assets r ON r.id = x.asset_id WHERE r.company_id <> x.company_id)),
            ('cmms_predictive_alerts.asset_id', (SELECT COUNT(*) FROM cmms_predictive_alerts x JOIN assets r ON r.id = x.asset_id WHERE r.company_id <> x.company_id))
        ) AS v(ref, n)
    LOOP
        IF rec.n > 0 THEN
            total   := total + rec.n;
            details := details || format('%s=%s ', rec.ref, rec.n);
        END IF;
    END LOOP;

    IF total > 0 THEN
        RAISE EXCEPTION 'cmms: % cross-company references, see docs/operations/qms-cmms-audit-data-checks.md', total
            USING DETAIL = trim(details);
    END IF;
END
$$;

-- Composite key targets.
ALTER TABLE assets         ADD CONSTRAINT uq_assets_company_id         UNIQUE (company_id, id);
ALTER TABLE locations      ADD CONSTRAINT uq_locations_company_id      UNIQUE (company_id, id);
ALTER TABLE work_orders    ADD CONSTRAINT uq_work_orders_company_id    UNIQUE (company_id, id);
ALTER TABLE task_templates ADD CONSTRAINT uq_task_templates_company_id UNIQUE (company_id, id);

-- Composite references.
ALTER TABLE work_orders ADD CONSTRAINT fk_work_orders_company_asset
    FOREIGN KEY (company_id, asset_id) REFERENCES assets (company_id, id);
ALTER TABLE work_orders ADD CONSTRAINT fk_work_orders_company_location
    FOREIGN KEY (company_id, location_id) REFERENCES locations (company_id, id);
ALTER TABLE assets ADD CONSTRAINT fk_assets_company_location
    FOREIGN KEY (company_id, location_id) REFERENCES locations (company_id, id);
ALTER TABLE assets ADD CONSTRAINT fk_assets_company_parent
    FOREIGN KEY (company_id, parent_id) REFERENCES assets (company_id, id);
ALTER TABLE locations ADD CONSTRAINT fk_locations_company_parent
    FOREIGN KEY (company_id, parent_id) REFERENCES locations (company_id, id);
ALTER TABLE pm_schedules ADD CONSTRAINT fk_pm_schedules_company_asset
    FOREIGN KEY (company_id, asset_id) REFERENCES assets (company_id, id);
ALTER TABLE pm_schedules ADD CONSTRAINT fk_pm_schedules_company_task_template
    FOREIGN KEY (company_id, task_template_id) REFERENCES task_templates (company_id, id);
ALTER TABLE cmms_iot_sensors ADD CONSTRAINT fk_cmms_iot_sensors_company_asset
    FOREIGN KEY (company_id, asset_id) REFERENCES assets (company_id, id) ON DELETE CASCADE;
ALTER TABLE cmms_predictive_alerts ADD CONSTRAINT fk_cmms_predictive_alerts_company_asset
    FOREIGN KEY (company_id, asset_id) REFERENCES assets (company_id, id) ON DELETE CASCADE;
