-- Company scope (all audit timeline queries): an audit row is hidden from
-- company C when it is explicitly another company's, that is when
--   (a) meta->>'company_id' is a positive integer other than C, or
--   (b) the journal entry it resolves to (directly for entity
--       'journal_entries', or through source_links) is foreign to C: any line
--       tagged with dim_company_id <> C or posting to an account whose
--       company_id <> C. This is the EntryForeignToCompany predicate
--       (internal/accounting/journals/repository.go).
-- audit_logs has no company column, so rows with neither attribution stay
-- visible to every company, except those about the sign-ins and the protection of
-- an account (entity 'account_security'): these are shown to the company of a user
-- who works in no other. sqlc.arg(company_id) always comes from the session.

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
      AND sl.ref_id::text = a.entity_id::text
LEFT JOIN journal_entries je
       ON (a.entity = 'journal_entries' AND je.id::text = a.entity_id::text)
       OR (sl.je_id = je.id)
LEFT JOIN periods p ON p.id = je.period_id
WHERE a.occurred_at BETWEEN sqlc.arg(from_at) AND sqlc.arg(to_at)
  AND (sqlc.narg(actor)::text IS NULL OR a.actor_id::text = sqlc.narg(actor)::text)
  AND (sqlc.narg(entity)::text IS NULL OR a.entity = sqlc.narg(entity)::text)
  AND (sqlc.narg(action)::text IS NULL OR a.action = sqlc.narg(action)::text)
  AND COALESCE(CASE WHEN a.meta->>'company_id' ~ '^[1-9][0-9]{0,17}$'
                    THEN (a.meta->>'company_id')::bigint END,
               sqlc.arg(company_id)::bigint) = sqlc.arg(company_id)::bigint
  AND (a.entity <> 'account_security' OR (
        EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id = sqlc.arg(company_id)::bigint)
        AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id <> sqlc.arg(company_id)::bigint)))
  AND (je.id IS NULL OR NOT EXISTS (
        SELECT 1 FROM journal_lines jl
        LEFT JOIN accounts ac ON ac.id = jl.account_id
        WHERE jl.je_id = je.id
          AND ((jl.dim_company_id IS NOT NULL AND jl.dim_company_id <> sqlc.arg(company_id)::bigint)
            OR (ac.company_id IS NOT NULL AND ac.company_id <> sqlc.arg(company_id)::bigint))))
ORDER BY a.occurred_at DESC
LIMIT sqlc.arg(limit_rows) OFFSET sqlc.arg(offset_rows);

-- name: AuditTimelineAll :many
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
      AND sl.ref_id::text = a.entity_id::text
LEFT JOIN journal_entries je
       ON (a.entity = 'journal_entries' AND je.id::text = a.entity_id::text)
       OR (sl.je_id = je.id)
LEFT JOIN periods p ON p.id = je.period_id
WHERE a.occurred_at BETWEEN sqlc.arg(from_at) AND sqlc.arg(to_at)
  AND (sqlc.narg(actor)::text IS NULL OR a.actor_id::text = sqlc.narg(actor)::text)
  AND (sqlc.narg(entity)::text IS NULL OR a.entity = sqlc.narg(entity)::text)
  AND (sqlc.narg(action)::text IS NULL OR a.action = sqlc.narg(action)::text)
  AND COALESCE(CASE WHEN a.meta->>'company_id' ~ '^[1-9][0-9]{0,17}$'
                    THEN (a.meta->>'company_id')::bigint END,
               sqlc.arg(company_id)::bigint) = sqlc.arg(company_id)::bigint
  AND (a.entity <> 'account_security' OR (
        EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id = sqlc.arg(company_id)::bigint)
        AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id <> sqlc.arg(company_id)::bigint)))
  AND (je.id IS NULL OR NOT EXISTS (
        SELECT 1 FROM journal_lines jl
        LEFT JOIN accounts ac ON ac.id = jl.account_id
        WHERE jl.je_id = je.id
          AND ((jl.dim_company_id IS NOT NULL AND jl.dim_company_id <> sqlc.arg(company_id)::bigint)
            OR (ac.company_id IS NOT NULL AND ac.company_id <> sqlc.arg(company_id)::bigint))))
ORDER BY a.occurred_at DESC;

-- name: AuditTimelineLimited :many
-- Same rows and order as AuditTimelineAll, capped in SQL. The PDF export asks
-- for one row more than it prints so it can tell that the result was cut.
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
      AND sl.ref_id::text = a.entity_id::text
LEFT JOIN journal_entries je
       ON (a.entity = 'journal_entries' AND je.id::text = a.entity_id::text)
       OR (sl.je_id = je.id)
LEFT JOIN periods p ON p.id = je.period_id
WHERE a.occurred_at BETWEEN sqlc.arg(from_at) AND sqlc.arg(to_at)
  AND (sqlc.narg(actor)::text IS NULL OR a.actor_id::text = sqlc.narg(actor)::text)
  AND (sqlc.narg(entity)::text IS NULL OR a.entity = sqlc.narg(entity)::text)
  AND (sqlc.narg(action)::text IS NULL OR a.action = sqlc.narg(action)::text)
  AND COALESCE(CASE WHEN a.meta->>'company_id' ~ '^[1-9][0-9]{0,17}$'
                    THEN (a.meta->>'company_id')::bigint END,
               sqlc.arg(company_id)::bigint) = sqlc.arg(company_id)::bigint
  AND (a.entity <> 'account_security' OR (
        EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id = sqlc.arg(company_id)::bigint)
        AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments w WHERE w.user_id = a.actor_id AND w.company_id <> sqlc.arg(company_id)::bigint)))
  AND (je.id IS NULL OR NOT EXISTS (
        SELECT 1 FROM journal_lines jl
        LEFT JOIN accounts ac ON ac.id = jl.account_id
        WHERE jl.je_id = je.id
          AND ((jl.dim_company_id IS NOT NULL AND jl.dim_company_id <> sqlc.arg(company_id)::bigint)
            OR (ac.company_id IS NOT NULL AND ac.company_id <> sqlc.arg(company_id)::bigint))))
ORDER BY a.occurred_at DESC
LIMIT sqlc.arg(limit_rows);
