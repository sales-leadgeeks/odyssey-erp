-- Timetables, runs and their files are lost.
SET lock_timeout = '5s';
DROP TABLE saved_report_deliveries;
DROP TABLE saved_report_files;
DROP TABLE saved_report_runs;
DROP TABLE saved_report_recipients;
DROP TABLE saved_report_schedules;
ALTER TABLE connector_connections DROP CONSTRAINT connector_connections_id_company_key;
ALTER TABLE report_settings DROP COLUMN names_leave, DROP COLUMN keep_files_days;
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name = 'report.schedule.manage');
DELETE FROM permissions WHERE name = 'report.schedule.manage';
RESET lock_timeout;
