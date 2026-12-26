-- name: GetReportSettings :one
-- What a company has decided about its reports, or the defaults.
SELECT COALESCE(s.smallest_group, 5)::int AS smallest_group FROM companies c LEFT JOIN report_settings s ON s.company_id = c.id WHERE c.id = @company_id;

-- name: SaveReportSettings :execrows
-- No row when somebody else has changed them since they were read.
INSERT INTO report_settings (company_id, smallest_group, updated_by) SELECT @company_id::bigint, @smallest_group::int, @updated_by::bigint
WHERE @smallest_group_was::int = COALESCE((SELECT x.smallest_group FROM report_settings x WHERE x.company_id = @company_id::bigint), 5)
ON CONFLICT (company_id) DO UPDATE SET smallest_group = EXCLUDED.smallest_group, updated_by = EXCLUDED.updated_by, updated_at = NOW() WHERE report_settings.smallest_group = @smallest_group_was::int;
