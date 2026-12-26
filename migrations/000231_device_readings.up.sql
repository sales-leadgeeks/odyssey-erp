-- A device gives every reading and every test result a key of its own, and may send it again until it has an answer:
-- the same key and time of the same sensor or equipment is stored once. The time belongs to it, because a counter begins
-- again when its device does. What came in by other ways has no key.
--
-- Builds an index on each of the two tables, and one more with which the latest readings of a sensor are found: until
-- now all of them were read. Both tables take no new rows meanwhile.
ALTER TABLE cmms_iot_readings ADD COLUMN device_key VARCHAR(100);
CREATE UNIQUE INDEX uq_cmms_iot_readings_device_key ON cmms_iot_readings (sensor_id, device_key, timestamp) WHERE device_key IS NOT NULL;
CREATE INDEX idx_cmms_iot_readings_latest ON cmms_iot_readings (sensor_id, timestamp DESC, id DESC);
ALTER TABLE qms_ate_test_results ADD COLUMN device_key VARCHAR(100);
CREATE UNIQUE INDEX uq_qms_ate_test_results_device_key ON qms_ate_test_results (equipment_id, device_key, tested_at) WHERE device_key IS NOT NULL;
