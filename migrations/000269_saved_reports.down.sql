-- Reports that people have saved are lost.
SET lock_timeout = '5s';
DROP TABLE dashboard_widgets;
ALTER TABLE saved_reports DROP CONSTRAINT saved_reports_version_fkey;
DROP TABLE saved_report_versions;
DROP TABLE saved_reports;
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name = 'report.share');
DELETE FROM permissions WHERE name = 'report.share';
RESET lock_timeout;
