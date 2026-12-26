-- name: GetReportSettings :one
-- What a company has decided about its reports, or the defaults.
SELECT COALESCE(s.smallest_group, 5)::int AS smallest_group FROM companies c LEFT JOIN report_settings s ON s.company_id = c.id WHERE c.id = @company_id;

-- name: SaveReportSettings :execrows
-- No row when somebody else has changed them since they were read.
INSERT INTO report_settings (company_id, smallest_group, updated_by) SELECT @company_id::bigint, @smallest_group::int, @updated_by::bigint
WHERE @smallest_group_was::int = COALESCE((SELECT x.smallest_group FROM report_settings x WHERE x.company_id = @company_id::bigint), 5)
ON CONFLICT (company_id) DO UPDATE SET smallest_group = EXCLUDED.smallest_group, updated_by = EXCLUDED.updated_by, updated_at = NOW() WHERE report_settings.smallest_group = @smallest_group_was::int;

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
