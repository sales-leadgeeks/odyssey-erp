-- The limits, who set them, the units and the number of days are lost. Alerts stay, without their work orders.
DROP TABLE cmms_settings;
ALTER TABLE cmms_predictive_alerts DROP COLUMN work_order_id;
DROP INDEX idx_cmms_predictive_alerts_sensor;
DROP INDEX uq_cmms_sensor_alert_open;
CREATE UNIQUE INDEX uq_cmms_predictive_alert_open
    ON cmms_predictive_alerts (company_id, asset_id, sensor_id, model_id)
    WHERE resolved_at IS NULL AND sensor_id IS NOT NULL AND model_id IS NOT NULL;
ALTER TABLE cmms_iot_sensors DROP CONSTRAINT cmms_iot_sensors_limits_check, DROP CONSTRAINT IF EXISTS finite_numbers,
    DROP COLUMN unit, DROP COLUMN alarm_low, DROP COLUMN warning_low, DROP COLUMN warning_high, DROP COLUMN alarm_high, DROP COLUMN limits_changed_by, DROP COLUMN limits_changed_at;
SELECT keep_numbers_finite('cmms_iot_sensors');
