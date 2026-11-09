-- 000138 down: drop the composite company foreign keys, then their unique
-- targets, in reverse order. The single-column foreign keys (including the
-- ON DELETE CASCADE ones on cmms_iot_sensors and cmms_predictive_alerts) are
-- untouched, so dropping the composite keys restores the 000137 behaviour.

ALTER TABLE cmms_predictive_alerts DROP CONSTRAINT IF EXISTS fk_cmms_predictive_alerts_company_asset;
ALTER TABLE cmms_iot_sensors DROP CONSTRAINT IF EXISTS fk_cmms_iot_sensors_company_asset;
ALTER TABLE pm_schedules DROP CONSTRAINT IF EXISTS fk_pm_schedules_company_task_template;
ALTER TABLE pm_schedules DROP CONSTRAINT IF EXISTS fk_pm_schedules_company_asset;
ALTER TABLE locations DROP CONSTRAINT IF EXISTS fk_locations_company_parent;
ALTER TABLE assets DROP CONSTRAINT IF EXISTS fk_assets_company_parent;
ALTER TABLE assets DROP CONSTRAINT IF EXISTS fk_assets_company_location;
ALTER TABLE work_orders DROP CONSTRAINT IF EXISTS fk_work_orders_company_location;
ALTER TABLE work_orders DROP CONSTRAINT IF EXISTS fk_work_orders_company_asset;

ALTER TABLE task_templates DROP CONSTRAINT IF EXISTS uq_task_templates_company_id;
ALTER TABLE work_orders DROP CONSTRAINT IF EXISTS uq_work_orders_company_id;
ALTER TABLE locations DROP CONSTRAINT IF EXISTS uq_locations_company_id;
ALTER TABLE assets DROP CONSTRAINT IF EXISTS uq_assets_company_id;
