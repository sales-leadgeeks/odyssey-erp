-- An audit record is shown to its company alone. Records without one, about what every
-- company uses or from before 000179, are read with company_id NULL, which the page allows
-- to administrators of the whole installation.

-- name: AuditTimelineWindow :many
SELECT a.occurred_at AS at,
       COALESCE(u.email, a.actor_id::text) AS actor,
       a.action,
       a.entity,
       a.entity_id::text AS entity_id,
       je.number AS journal_no,
       p.code AS period_code
FROM audit_logs a
LEFT JOIN users u ON u.id = a.actor_id
LEFT JOIN source_links sl
       ON sl.module = a.entity
      AND sl.ref_id = CASE WHEN a.entity_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN a.entity_id::uuid END
LEFT JOIN journal_entries je
       ON je.id = COALESCE(CASE WHEN a.entity IN ('journal_entry', 'journal_entries') AND a.entity_id ~ '^[0-9]{1,18}$' THEN a.entity_id::bigint END, sl.je_id)
LEFT JOIN periods p ON p.id = je.period_id
WHERE a.occurred_at >= sqlc.arg(from_at) AND a.occurred_at < sqlc.arg(before_at)
  AND (sqlc.narg(actor)::text IS NULL OR a.actor_id::text = sqlc.narg(actor)::text OR POSITION(LOWER(sqlc.narg(actor)::text) IN LOWER(u.email)) > 0)
  AND (sqlc.narg(entity)::text IS NULL OR a.entity = sqlc.narg(entity)::text)
  AND (sqlc.narg(action)::text IS NULL OR a.action = sqlc.narg(action)::text)
  AND (a.company_id = sqlc.narg(company_id)::bigint OR (sqlc.narg(company_id)::bigint IS NULL AND a.company_id IS NULL))
ORDER BY a.occurred_at DESC, a.id DESC
LIMIT sqlc.arg(limit_rows) OFFSET sqlc.arg(offset_rows);

-- name: AuditTimelineLimited :many
-- Same rows and order, capped in SQL. The exports ask for one row more than they
-- hold, so that they can tell that the result was cut.
SELECT a.occurred_at AS at,
       COALESCE(u.email, a.actor_id::text) AS actor,
       a.action,
       a.entity,
       a.entity_id::text AS entity_id,
       je.number AS journal_no,
       p.code AS period_code
FROM audit_logs a
LEFT JOIN users u ON u.id = a.actor_id
LEFT JOIN source_links sl
       ON sl.module = a.entity
      AND sl.ref_id = CASE WHEN a.entity_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN a.entity_id::uuid END
LEFT JOIN journal_entries je
       ON je.id = COALESCE(CASE WHEN a.entity IN ('journal_entry', 'journal_entries') AND a.entity_id ~ '^[0-9]{1,18}$' THEN a.entity_id::bigint END, sl.je_id)
LEFT JOIN periods p ON p.id = je.period_id
WHERE a.occurred_at >= sqlc.arg(from_at) AND a.occurred_at < sqlc.arg(before_at)
  AND (sqlc.narg(actor)::text IS NULL OR a.actor_id::text = sqlc.narg(actor)::text OR POSITION(LOWER(sqlc.narg(actor)::text) IN LOWER(u.email)) > 0)
  AND (sqlc.narg(entity)::text IS NULL OR a.entity = sqlc.narg(entity)::text)
  AND (sqlc.narg(action)::text IS NULL OR a.action = sqlc.narg(action)::text)
  AND (a.company_id = sqlc.narg(company_id)::bigint OR (sqlc.narg(company_id)::bigint IS NULL AND a.company_id IS NULL))
ORDER BY a.occurred_at DESC, a.id DESC
LIMIT sqlc.arg(limit_rows);
