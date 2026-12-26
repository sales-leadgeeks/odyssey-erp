-- Limits of each sensor in place of one constant in the program (more than 1000, looked at only when somebody asked).
-- A reading below a lower or above an upper limit raises an alert when it is stored. A sensor has no limits until
-- somebody sets them, also not the 1000 of before.
--
-- A sensor has one open alert. Until now there could be one for each model, and there can be none for limits, which have
-- no model. Of several open ones the oldest stays open, and the others are closed with this migration; they are listed by
--   SELECT sensor_id, COUNT(*) FROM cmms_predictive_alerts WHERE resolved_at IS NULL AND sensor_id IS NOT NULL GROUP BY 1 HAVING COUNT(*) > 1;
ALTER TABLE cmms_iot_sensors
    ADD COLUMN unit VARCHAR(20) NOT NULL DEFAULT '',
    ADD COLUMN alarm_low NUMERIC(15, 4),
    ADD COLUMN warning_low NUMERIC(15, 4),
    ADD COLUMN warning_high NUMERIC(15, 4),
    ADD COLUMN alarm_high NUMERIC(15, 4),
    ADD COLUMN limits_changed_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN limits_changed_at TIMESTAMPTZ,
    ADD CONSTRAINT cmms_iot_sensors_limits_check CHECK (alarm_low <= warning_low AND warning_high <= alarm_high AND warning_low < warning_high
        AND alarm_low < warning_high AND warning_low < alarm_high AND alarm_low < alarm_high);
SELECT keep_numbers_finite('cmms_iot_sensors');

UPDATE cmms_predictive_alerts a SET resolved_at = NOW() WHERE a.resolved_at IS NULL AND a.sensor_id IS NOT NULL
    AND a.id <> (SELECT MIN(b.id) FROM cmms_predictive_alerts b WHERE b.resolved_at IS NULL AND b.sensor_id = a.sensor_id);
DROP INDEX uq_cmms_predictive_alert_open;
CREATE UNIQUE INDEX uq_cmms_sensor_alert_open ON cmms_predictive_alerts (sensor_id) WHERE resolved_at IS NULL AND sensor_id IS NOT NULL;
CREATE INDEX idx_cmms_predictive_alerts_sensor ON cmms_predictive_alerts (sensor_id, generated_at DESC);

-- The work order that an alert became. While it is open, the sensor raises no other alert, unless it gets worse.
ALTER TABLE cmms_predictive_alerts ADD COLUMN work_order_id BIGINT,
    ADD CONSTRAINT fk_cmms_predictive_alerts_company_work_order FOREIGN KEY (company_id, work_order_id) REFERENCES work_orders (company_id, id) ON DELETE SET NULL (work_order_id);

-- What a company decides about maintenance. Without a number of days, readings are kept for ever.
CREATE TABLE cmms_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies (id) ON DELETE CASCADE,
    keep_readings_days INTEGER CHECK (keep_readings_days BETWEEN 1 AND 36500),
    changed_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
    changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
