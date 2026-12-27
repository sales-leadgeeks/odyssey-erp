-- name: GetReportSettings :one
-- What a company has decided about its reports, or the defaults.
SELECT COALESCE(s.smallest_group, 5)::int AS smallest_group, COALESCE(s.names_leave, FALSE)::boolean AS names_leave, COALESCE(s.keep_files_days, 30)::int AS keep_files_days
FROM companies c LEFT JOIN report_settings s ON s.company_id = c.id WHERE c.id = @company_id;

-- name: LockCompanyReports :exec
-- Changes of the settings wait for each other.
SELECT 1 FROM companies WHERE id = @company_id FOR NO KEY UPDATE;

-- name: SaveReportSettings :exec
INSERT INTO report_settings (company_id, smallest_group, names_leave, keep_files_days, updated_by) VALUES (@company_id, @smallest_group, @names_leave, @keep_files_days, @updated_by)
ON CONFLICT (company_id) DO UPDATE SET smallest_group = EXCLUDED.smallest_group, names_leave = EXCLUDED.names_leave, keep_files_days = EXCLUDED.keep_files_days, updated_by = EXCLUDED.updated_by, updated_at = NOW();

-- name: ListSavedReports :many
-- Those of a user and those that are shared.
SELECT r.id, r.name, r.shared, r.owner_id, COALESCE(NULLIF(u.name, ''), u.email)::text AS owner, r.version, v.definition, r.updated_at
FROM saved_reports r JOIN saved_report_versions v ON v.report_id = r.id AND v.version = r.version JOIN users u ON u.id = r.owner_id
WHERE r.company_id = @company_id AND r.removed_at IS NULL AND (r.owner_id = @user_id OR r.shared) ORDER BY LOWER(r.name), r.id;

-- name: GetSavedReport :one
-- One that a user may look at, in a version or, for 0, as it is now.
SELECT r.id, r.name, r.shared, r.owner_id, COALESCE(NULLIF(u.name, ''), u.email)::text AS owner, r.version, v.version AS shown, v.definition, r.updated_at
FROM saved_reports r JOIN saved_report_versions v ON v.report_id = r.id AND v.version = CASE WHEN @version::int = 0 THEN r.version ELSE @version::int END JOIN users u ON u.id = r.owner_id
WHERE r.id = @id AND r.company_id = @company_id AND r.removed_at IS NULL AND (r.owner_id = @user_id OR r.shared);

-- name: LockSavedReport :one
SELECT owner_id, name, shared, version FROM saved_reports WHERE id = @id AND company_id = @company_id AND removed_at IS NULL AND (owner_id = @user_id OR shared) FOR UPDATE;

-- name: AddSavedReport :one
INSERT INTO saved_reports (company_id, owner_id, name, shared) VALUES (@company_id, @owner_id, @name, @shared) RETURNING id;

-- name: AddSavedReportVersion :exec
INSERT INTO saved_report_versions (report_id, version, company_id, definition, created_by) VALUES (@report_id, @version, @company_id, @definition, @created_by);

-- name: UseSavedReportVersion :exec
UPDATE saved_reports SET version = @version, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: NameSavedReport :exec
UPDATE saved_reports SET name = @name, shared = @shared, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: RemoveSavedReport :exec
UPDATE saved_reports SET removed_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: ListSavedReportVersions :many
SELECT v.version, v.created_at, COALESCE(NULLIF(u.name, ''), u.email)::text AS author FROM saved_report_versions v JOIN users u ON u.id = v.created_by
WHERE v.report_id = @report_id AND v.company_id = @company_id ORDER BY v.version DESC;

-- name: ListDashboardWidgets :many
-- Those of a user. A report that was removed, or is no longer shared with them, has no name.
SELECT w.id, w.report_id, w.definition, w.total_of, w.place, COALESCE(r.name, '')::text AS report_name
FROM dashboard_widgets w LEFT JOIN saved_reports r ON r.id = w.report_id AND r.company_id = w.company_id AND r.removed_at IS NULL AND (r.owner_id = w.user_id OR r.shared)
WHERE w.company_id = @company_id AND w.user_id = @user_id ORDER BY w.place, w.id;

-- name: LockDashboard :exec
-- Changes of what is on the dashboard of a user wait for each other.
SELECT 1 FROM users WHERE id = @user_id FOR NO KEY UPDATE;

-- name: AddDashboardWidget :one
INSERT INTO dashboard_widgets (company_id, user_id, report_id, definition, total_of, place)
SELECT @company_id::bigint, @user_id::bigint, sqlc.narg(report_id)::bigint, sqlc.narg(definition)::jsonb, @total_of::text, COALESCE((SELECT MAX(w.place) FROM dashboard_widgets w WHERE w.company_id = @company_id::bigint AND w.user_id = @user_id::bigint), 0) + 1 RETURNING id;

-- name: PlaceDashboardWidget :execrows
UPDATE dashboard_widgets SET place = @place WHERE id = @id AND company_id = @company_id AND user_id = @user_id;

-- name: RemoveDashboardWidget :execrows
DELETE FROM dashboard_widgets WHERE id = @id AND company_id = @company_id AND user_id = @user_id;

-- name: TakeSavedReport :execrows
-- A private report whose owner is gone goes to somebody who may look after the reports of the company.
UPDATE saved_reports r SET owner_id = @user_id, updated_at = NOW() FROM users o
WHERE r.id = @id AND r.company_id = @company_id AND r.removed_at IS NULL AND r.owner_id = @was::bigint AND NOT r.shared AND o.id = r.owner_id
    AND NOT (o.is_active AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = o.id AND a.company_id = r.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())));

-- name: AddReportSchedule :one
INSERT INTO saved_report_schedules (company_id, report_id, owner_id, every, weekday, month_day, runs_at, format, by_email, connection_id)
VALUES (@company_id, @report_id, @owner_id, @every, sqlc.narg(weekday), sqlc.narg(month_day), CAST(@runs_at::text AS time), @format, @by_email, sqlc.narg(connection_id)) RETURNING id;

-- name: ChangeReportSchedule :execrows
-- No row when somebody else has changed it since it was read. A time that has passed waits for the next one.
UPDATE saved_report_schedules SET every = @every, weekday = sqlc.narg(weekday), month_day = sqlc.narg(month_day), runs_at = CAST(@runs_at::text AS time), format = @format, by_email = @by_email, connection_id = sqlc.narg(connection_id),
    last_slot = NOW(), version = version + 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND version = @version;

-- name: SetReportScheduleActive :exec
UPDATE saved_report_schedules SET active = @active, stopped = '', last_slot = NOW(), version = version + 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: StopReportSchedule :execrows
UPDATE saved_report_schedules SET active = FALSE, stopped = @reason, version = version + 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND active;

-- name: TakeReportSchedule :execrows
-- Somebody else sends it from now on. A time that has passed waits for the next one.
UPDATE saved_report_schedules SET owner_id = @user_id, active = TRUE, stopped = '', last_slot = NOW(), version = version + 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND version = @version;

-- name: StopOwnReportSchedules :exec
-- Those by which somebody sends a report that they remove. The worker stops those of others and tells them.
UPDATE saved_report_schedules SET active = FALSE, version = version + 1, updated_at = NOW() WHERE report_id = @report_id AND company_id = @company_id AND owner_id = @owner_id AND active;

-- name: LockReportSchedule :exec
SELECT 1 FROM saved_report_schedules WHERE id = @id AND company_id = @company_id FOR UPDATE;

-- name: LastAskedReportRun :one
-- When somebody last did not wait for the time, and whether a run is not over yet.
SELECT COALESCE(MAX(created_at) FILTER (WHERE asked_by IS NOT NULL), 'epoch')::timestamptz AS asked_at, COALESCE(BOOL_OR(status IN ('WAITING', 'RUNNING')), FALSE)::boolean AS busy
FROM saved_report_runs WHERE schedule_id = @schedule_id AND company_id = @company_id;

-- name: RemoveReportSchedule :exec
DELETE FROM saved_report_schedules WHERE id = @id AND company_id = @company_id;

-- name: ListReportSchedules :many
-- With id 0, those that a user may look after: their own, with everybody those of shared reports, and those of shared
-- reports whose sender is gone, that is has no open account or no role in the company. A private report whose owner is
-- gone counts as shared for whoever looks after everybody's. What a report is called and shows is empty when the user can
-- no longer open it: it was shared once.
WITH here AS (
    SELECT u.id FROM users u WHERE u.is_active AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
), reports AS (
    SELECT r.id, r.name, r.owner_id, r.shared, r.version, (r.shared OR r.owner_id = @user_id::bigint OR (@everybody::boolean AND r.owner_id NOT IN (SELECT h.id FROM here h)))::boolean AS opens
    FROM saved_reports r WHERE r.company_id = @company_id AND r.removed_at IS NULL
)
SELECT s.id, s.report_id, s.owner_id, COALESCE(NULLIF(u.name, ''), u.email)::text AS owner, s.every, s.weekday, s.month_day, TO_CHAR(s.runs_at, 'HH24:MI')::text AS runs_at, s.format, s.by_email, s.connection_id, COALESCE(k.name, '')::text AS connection_name, s.active, s.stopped, s.last_slot, s.version,
    (CASE WHEN r.opens THEN r.name ELSE '' END)::text AS report_name, r.shared, r.owner_id AS report_owner_id, v.definition, r.version AS report_version, r.opens, (s.owner_id NOT IN (SELECT h.id FROM here h))::boolean AS sender_gone,
    (SELECT COUNT(*) FROM saved_report_recipients p WHERE p.schedule_id = s.id) AS recipients, COALESCE((SELECT x.status FROM saved_report_runs x WHERE x.schedule_id = s.id ORDER BY x.id DESC LIMIT 1), '')::text AS last_status
FROM saved_report_schedules s JOIN reports r ON r.id = s.report_id JOIN saved_report_versions v ON v.report_id = r.id AND v.version = r.version JOIN users u ON u.id = s.owner_id LEFT JOIN connector_connections k ON k.id = s.connection_id AND k.company_id = s.company_id
WHERE s.company_id = @company_id AND (@id::bigint = 0 OR s.id = @id::bigint) AND (s.owner_id = @user_id::bigint OR (r.opens AND (@everybody::boolean OR s.owner_id NOT IN (SELECT h.id FROM here h)))) ORDER BY LOWER(r.name), s.id;

-- name: AddReportRecipient :exec
INSERT INTO saved_report_recipients (schedule_id, company_id, user_id) VALUES (@schedule_id, @company_id, @user_id) ON CONFLICT DO NOTHING;

-- name: ClearReportRecipients :exec
DELETE FROM saved_report_recipients WHERE schedule_id = @schedule_id AND company_id = @company_id;

-- name: ListReportRecipients :many
SELECT p.user_id, COALESCE(NULLIF(u.name, ''), u.email)::text AS name FROM saved_report_recipients p JOIN users u ON u.id = p.user_id WHERE p.schedule_id = @schedule_id AND p.company_id = @company_id ORDER BY 2, 1;

-- name: ListReportStaff :many
-- Who works in the company now, in all of it.
SELECT u.id, COALESCE(NULLIF(u.name, ''), u.email)::text AS name, u.email::text AS email FROM users u
WHERE u.is_active AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id AND a.branch_id IS NULL AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())) ORDER BY LOWER(COALESCE(NULLIF(u.name, ''), u.email)), u.id;

-- name: ListReportStores :many
-- The connections of a company that keep files.
SELECT id, name FROM connector_connections WHERE company_id = @company_id AND provider = 'awss3' AND status <> 'disabled' ORDER BY name, id;

-- name: ListDueReportSchedules :many
-- Every active timetable; which of them are due is worked out from their times. One whose report was removed is among them,
-- so that its sender hears of it.
SELECT s.id, s.company_id, s.every, s.weekday, s.month_day, TO_CHAR(s.runs_at, 'HH24:MI')::text AS runs_at, s.last_slot FROM saved_report_schedules s JOIN saved_reports r ON r.id = s.report_id WHERE s.active ORDER BY s.id;

-- name: TakeReportSlot :execrows
-- Of all workers, one takes a time.
UPDATE saved_report_schedules SET last_slot = @slot WHERE id = @id AND company_id = @company_id AND active AND last_slot < @slot;

-- name: AddReportRun :one
INSERT INTO saved_report_runs (company_id, schedule_id, report_id, version, report_name, slot, asked_by)
SELECT s.company_id, s.id, r.id, r.version, CASE WHEN r.shared OR r.owner_id = s.owner_id THEN r.name ELSE '' END, @slot::timestamptz, sqlc.narg(asked_by)::bigint FROM saved_report_schedules s JOIN saved_reports r ON r.id = s.report_id WHERE s.id = @schedule_id::bigint AND s.company_id = @company_id::bigint RETURNING id;

-- name: ListWaitingReportRuns :many
-- Runs that nobody is busy with: new ones, those to be tried again, and those whose worker was gone in the middle. One that
-- was tried so often that nobody tries it again is among them, to be ended.
SELECT id, company_id FROM saved_report_runs WHERE status = 'WAITING' OR (status = 'RUNNING' AND started_at < NOW() - INTERVAL '15 minutes') ORDER BY id LIMIT 200;

-- name: ClaimReportRun :one
-- A worker that is killed says nothing, so each try is counted before it begins. With too many the run is given to a
-- worker once more, to end it.
UPDATE saved_report_runs x SET status = 'RUNNING', tries = x.tries + 1, started_at = NOW() FROM saved_report_schedules s, saved_reports r, saved_report_versions v
WHERE x.id = @id AND x.company_id = @company_id AND (x.status = 'WAITING' OR (x.status = 'RUNNING' AND x.started_at < NOW() - INTERVAL '15 minutes'))
    AND s.id = x.schedule_id AND r.id = x.report_id AND v.report_id = x.report_id AND v.version = x.version
RETURNING x.id, x.schedule_id, x.report_id, x.slot, x.tries, x.file_name, x.row_count, s.owner_id, s.every, s.weekday, s.month_day, TO_CHAR(s.runs_at, 'HH24:MI')::text AS runs_at, s.format, s.by_email, s.connection_id, x.report_name, r.shared, r.owner_id AS report_owner_id, (r.removed_at IS NOT NULL)::boolean AS removed, v.definition;

-- name: GiveUpReportDeliveries :execrows
-- Those that a run which is given up has not come to, or was in the middle of.
UPDATE saved_report_deliveries SET status = 'FAILED', detail = @detail, updated_at = NOW() WHERE run_id = @run_id AND company_id = @company_id AND status IN ('WAITING', 'SENDING');

-- name: ReportRunExists :one
SELECT EXISTS (SELECT 1 FROM saved_report_runs WHERE id = @id AND company_id = @company_id);

-- name: KeepReportFile :exec
INSERT INTO saved_report_files (run_id, company_id, partly, row_count, content) VALUES (@run_id, @company_id, @partly, @row_count, @content) ON CONFLICT (run_id, partly) DO NOTHING;

-- name: DescribeReportRun :exec
UPDATE saved_report_runs SET row_count = @row_count, period_from = @period_from, period_until = @period_until, file_name = @file_name, file_size = @file_size WHERE id = @id AND company_id = @company_id;

-- name: AddReportDeliveries :exec
INSERT INTO saved_report_deliveries (company_id, run_id, user_id, connection_id)
SELECT x.company_id, x.id, p.user_id, NULL FROM saved_report_runs x JOIN saved_report_recipients p ON p.schedule_id = x.schedule_id WHERE x.id = @run_id AND x.company_id = @company_id
UNION ALL SELECT x.company_id, x.id, NULL, s.connection_id FROM saved_report_runs x JOIN saved_report_schedules s ON s.id = x.schedule_id WHERE x.id = @run_id AND x.company_id = @company_id AND s.connection_id IS NOT NULL
ON CONFLICT DO NOTHING;

-- name: ListReportDeliveries :many
SELECT d.id, d.user_id, d.connection_id, d.status, d.emailed, d.detail, d.updated_at, COALESCE(NULLIF(u.name, ''), u.email, k.name, '')::text AS name
FROM saved_report_deliveries d LEFT JOIN users u ON u.id = d.user_id LEFT JOIN connector_connections k ON k.id = d.connection_id AND k.company_id = d.company_id WHERE d.run_id = @run_id AND d.company_id = @company_id ORDER BY (d.user_id IS NULL), 8, d.id;

-- name: TakeReportDelivery :execrows
-- A file can be put in its place twice. An email cannot be taken back: one that was on its way when a worker stopped is not sent again.
UPDATE saved_report_deliveries SET status = 'SENDING', updated_at = NOW() WHERE id = @id AND company_id = @company_id AND (status = 'WAITING' OR (status = 'SENDING' AND connection_id IS NOT NULL));

-- name: EndReportDelivery :exec
UPDATE saved_report_deliveries SET status = @status, emailed = @emailed, detail = @detail, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: EndReportRun :exec
UPDATE saved_report_runs SET status = @status, problem = @problem, ended_at = CASE WHEN @status = 'WAITING' THEN NULL ELSE NOW() END WHERE id = @id AND company_id = @company_id;

-- name: LastReportFor :one
-- The last run of a timetable that somebody got, 0 for none.
SELECT COALESCE(MAX(d.run_id), 0)::bigint FROM saved_report_deliveries d JOIN saved_report_runs x ON x.id = d.run_id WHERE x.schedule_id = @schedule_id AND x.company_id = @company_id AND d.user_id = @user_id::bigint AND d.status = 'SENT';

-- name: GetReportFile :one
SELECT content, row_count FROM saved_report_files WHERE run_id = @run_id AND company_id = @company_id AND partly = @partly;

-- name: RemoveOldReportFiles :execrows
DELETE FROM saved_report_files f USING companies c LEFT JOIN report_settings s ON s.company_id = c.id WHERE c.id = f.company_id AND f.created_at < NOW() - MAKE_INTERVAL(days => COALESCE(s.keep_files_days, 30));

-- name: ListReportRuns :many
SELECT x.id, x.slot, x.asked_by, x.status, x.problem, x.row_count, x.ended_at, x.file_name, EXISTS (SELECT 1 FROM saved_report_files f WHERE f.run_id = x.id) AS kept,
    (SELECT COUNT(*) FROM saved_report_deliveries d WHERE d.run_id = x.id AND d.status = 'SENT') AS sent, (SELECT COUNT(*) FROM saved_report_deliveries d WHERE d.run_id = x.id AND d.status IN ('REFUSED', 'FAILED')) AS unsent
FROM saved_report_runs x WHERE x.schedule_id = @schedule_id AND x.company_id = @company_id ORDER BY x.id DESC LIMIT 50;

-- name: GetReportRun :one
-- A run for its owner, somebody who gets it, or with everybody whoever looks after shared reports, or after one whose owner
-- is gone. It has one file, or two when some of its rows are not for everybody.
WITH here AS (
    SELECT u.id FROM users u WHERE u.is_active AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
)
SELECT x.id, x.schedule_id, x.report_id, x.version, x.slot, x.status, x.problem, x.period_from, x.period_until, x.file_name, x.file_size, x.ended_at, x.report_name, v.definition, s.owner_id,
    COALESCE((SELECT f.row_count FROM saved_report_files f WHERE f.run_id = x.id AND NOT f.partly), -1)::int AS whole_rows, COALESCE((SELECT f.row_count FROM saved_report_files f WHERE f.run_id = x.id AND f.partly), -1)::int AS partly_rows,
    (s.owner_id = @user_id::bigint OR (@everybody::boolean AND (r.shared OR r.owner_id NOT IN (SELECT h.id FROM here h))))::boolean AS looks_after
FROM saved_report_runs x JOIN saved_report_schedules s ON s.id = x.schedule_id JOIN saved_reports r ON r.id = x.report_id JOIN saved_report_versions v ON v.report_id = x.report_id AND v.version = x.version
WHERE x.id = @id AND x.company_id = @company_id AND (s.owner_id = @user_id::bigint OR (@everybody::boolean AND (r.shared OR r.owner_id NOT IN (SELECT h.id FROM here h))) OR EXISTS (SELECT 1 FROM saved_report_deliveries d WHERE d.run_id = x.id AND d.user_id = @user_id::bigint AND d.status <> 'REFUSED'));

-- name: GetReportReader :one
-- Somebody, and whether they still have any role in the company.
SELECT u.is_active, u.email::text AS email, COALESCE(NULLIF(u.name, ''), u.email)::text AS name,
    EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())) AS works_here
FROM users u WHERE u.id = @id;
