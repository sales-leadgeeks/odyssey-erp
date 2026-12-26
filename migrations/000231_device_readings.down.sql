-- Readings and results stay; only their keys go. What a device sends again after that is stored again.
DROP INDEX uq_qms_ate_test_results_device_key;
ALTER TABLE qms_ate_test_results DROP COLUMN device_key;
DROP INDEX idx_cmms_iot_readings_latest;
DROP INDEX uq_cmms_iot_readings_device_key;
ALTER TABLE cmms_iot_readings DROP COLUMN device_key;
