-- name: ListPeriods :many
SELECT ap.id, ap.period_id, ap.company_id, ap.name, ap.start_date, ap.end_date, ap.status,
       ap.soft_closed_by, ap.soft_closed_at, ap.closed_by, ap.closed_at, ap.metadata, ap.created_at, ap.updated_at,
       COALESCE(lr.id, 0) AS latest_run_id
FROM accounting_periods ap
LEFT JOIN LATERAL (
    SELECT id
    FROM period_close_runs r
    WHERE r.period_id = ap.id AND r.company_id = $1 AND r.status <> 'CANCELLED'
    ORDER BY r.created_at DESC
    LIMIT 1
) lr ON TRUE
WHERE ap.company_id = $1
ORDER BY start_date DESC
LIMIT $2 OFFSET $3;

-- name: LoadPeriod :one
SELECT ap.id, ap.period_id, ap.company_id, ap.name, ap.start_date, ap.end_date, ap.status,
       ap.soft_closed_by, ap.soft_closed_at, ap.closed_by, ap.closed_at, ap.metadata, ap.created_at, ap.updated_at,
       COALESCE(lr.id, 0) AS latest_run_id
FROM accounting_periods ap
LEFT JOIN LATERAL (
    SELECT id
    FROM period_close_runs r
    WHERE r.period_id = ap.id AND r.status <> 'CANCELLED'
    ORDER BY r.created_at DESC
    LIMIT 1
) lr ON TRUE
WHERE ap.company_id = @company_id AND ap.id = @id;

-- name: LedgerPeriodStatus :one
-- OPEN, CLOSED (provisionally) or LOCKED for the companies together, and whether anybody keeps the month.
SELECT ledger_period_status(p.id, @companies::bigint[])::text AS status,
       ledger_period_kept(p.id)::boolean AS kept
FROM periods p WHERE p.id = @id;

-- name: LoadPeriodForUpdate :one
SELECT ap.id, ap.period_id, ap.company_id, ap.name, ap.start_date, ap.end_date, ap.status,
       ap.soft_closed_by, ap.soft_closed_at, ap.closed_by, ap.closed_at, ap.metadata, ap.created_at, ap.updated_at,
       COALESCE(lr.id, 0) AS latest_run_id
FROM accounting_periods ap
LEFT JOIN LATERAL (
    SELECT id
    FROM period_close_runs r
    WHERE r.period_id = ap.id AND r.status <> 'CANCELLED'
    ORDER BY r.created_at DESC
    LIMIT 1
) lr ON TRUE
WHERE ap.company_id = @company_id AND ap.id = @id
FOR UPDATE OF ap;

-- name: InsertLedgerMonth :one
-- The month of the ledger is one for all companies; whoever keeps it first makes it.
INSERT INTO periods (code, start_date, end_date, status)
SELECT CASE WHEN LENGTH(@code::text) > 20 OR EXISTS (SELECT 1 FROM periods taken WHERE taken.code = @code::text)
        THEN TO_CHAR(@start_date::date, 'YYYYMMDD') || '-' || TO_CHAR(@end_date::date, 'YYYYMMDD') ELSE @code::text END,
    @start_date::date, @end_date::date, 'OPEN'
ON CONFLICT (start_date, end_date) DO UPDATE SET updated_at = periods.updated_at
RETURNING id, status::text AS status;

-- name: OtherCalendar :one
-- Whether these dates overlap a month of the ledger with others. The same dates are fine, and so is a company
-- whose months differ from those of others already.
SELECT (NOT EXISTS (SELECT 1 FROM periods p WHERE p.start_date = @start_date::date AND p.end_date = @end_date::date)
   AND EXISTS (SELECT 1 FROM periods p WHERE p.start_date <= @end_date::date AND p.end_date >= @start_date::date)
   AND NOT EXISTS (SELECT 1 FROM accounting_periods mine JOIN periods p ON p.id <> mine.period_id AND p.start_date <= mine.end_date AND p.end_date >= mine.start_date
       WHERE mine.company_id = @company_id))::boolean AS other;

-- name: PeriodInUse :one
-- Whether anything refers to the month of a company.
SELECT (EXISTS (SELECT 1 FROM period_close_runs r WHERE r.period_id = a.id)
    OR EXISTS (SELECT 1 FROM tax_periods t WHERE t.accounting_period_id = a.id)
    OR EXISTS (SELECT 1 FROM board_packs b WHERE b.period_id = a.id)
    OR EXISTS (SELECT 1 FROM variance_rules v WHERE a.id IN (v.base_period_id, v.compare_period_id))
    OR EXISTS (SELECT 1 FROM variance_snapshots v WHERE v.period_id = a.id)
    OR EXISTS (SELECT 1 FROM elimination_runs e WHERE e.period_id = a.id)
    -- Others may have booked in the month without keeping it. They need somebody who does.
    OR EXISTS (SELECT 1 FROM journal_entries e WHERE e.period_id = a.period_id AND (e.company_id = a.company_id OR e.company_id IS NULL
        OR NOT EXISTS (SELECT 1 FROM accounting_periods o WHERE o.period_id = a.period_id AND o.id <> a.id))))::boolean AS used
FROM accounting_periods a WHERE a.id = @id AND a.company_id = @company_id;

-- name: DeleteAccountingPeriod :exec
DELETE FROM accounting_periods WHERE id = @id AND company_id = @company_id;

-- name: DeleteLedgerMonth :exec
-- The month of the ledger goes with the last company that kept it, if nothing was booked in it.
DELETE FROM periods p WHERE p.id = @id AND NOT ledger_period_kept(p.id)
    AND NOT EXISTS (SELECT 1 FROM journal_entries e WHERE e.period_id = p.id)
    AND NOT EXISTS (SELECT 1 FROM elimination_journal_headers e WHERE e.period_id = p.id)
    AND NOT EXISTS (SELECT 1 FROM fx_revaluation_runs f WHERE f.period_id = p.id);

-- name: InsertAccountingPeriod :one
INSERT INTO accounting_periods (period_id, company_id, name, start_date, end_date, status, metadata, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id;

-- name: UpdateAccountingPeriodStatus :execrows
UPDATE accounting_periods
SET status = sqlc.arg(status)::accounting_period_status,
    soft_closed_by = CASE
        WHEN sqlc.arg(status)::accounting_period_status = 'SOFT_CLOSED' THEN sqlc.narg(soft_closed_by)
        WHEN sqlc.arg(status)::accounting_period_status = 'OPEN' THEN NULL
        ELSE soft_closed_by
    END,
    soft_closed_at = CASE
        WHEN sqlc.arg(status)::accounting_period_status = 'SOFT_CLOSED' THEN NOW()
        WHEN sqlc.arg(status)::accounting_period_status = 'OPEN' THEN NULL
        ELSE soft_closed_at
    END,
    closed_by = CASE
        WHEN sqlc.arg(status)::accounting_period_status = 'HARD_CLOSED' THEN sqlc.narg(soft_closed_by)
        WHEN sqlc.arg(status)::accounting_period_status != 'HARD_CLOSED' THEN NULL
        ELSE closed_by
    END,
    closed_at = CASE
        WHEN sqlc.arg(status)::accounting_period_status = 'HARD_CLOSED' THEN NOW()
        WHEN sqlc.arg(status)::accounting_period_status != 'HARD_CLOSED' THEN NULL
        ELSE closed_at
    END,
    updated_at = NOW()
WHERE company_id = sqlc.arg(company_id) AND id = sqlc.arg(id);

-- name: TouchLedgerMonth :execrows
-- Postings lock the month of the ledger. Writing it makes a close wait for them, and makes those that
-- began before the close look again.
UPDATE periods SET updated_at = NOW()
WHERE id = (SELECT period_id FROM accounting_periods WHERE accounting_periods.id = @id AND accounting_periods.company_id = @company_id);

-- name: PeriodRangeConflict :one
-- A month that the company only has from migration 000200 may have other dates than its calendar.
SELECT 1
FROM accounting_periods
WHERE company_id = $1
  AND daterange(start_date, end_date, '[]') && daterange($2, $3, '[]')
  AND NOT (metadata ?| ARRAY['copied_from', 'shared_from', 'run_of'] AND (start_date, end_date) <> ($2, $3))
LIMIT 1;

-- name: PeriodHasActiveRun :one
SELECT 1 FROM period_close_runs
WHERE period_id = @period_id AND company_id = @company_id AND status <> 'CANCELLED'
LIMIT 1;

-- name: InsertCloseRun :one
INSERT INTO period_close_runs (company_id, period_id, status, created_by, notes)
VALUES ($1, $2, 'IN_PROGRESS', $3, $4)
RETURNING id, company_id, period_id, status, created_by, created_at, completed_at, notes;

-- name: InsertChecklistItem :one
INSERT INTO period_close_checklist_items (period_close_run_id, code, label)
VALUES ($1, $2, $3)
RETURNING id, period_close_run_id, code, label, status, assigned_to, completed_at, comment, created_at, updated_at;

-- name: LoadCloseRun :one
SELECT id, company_id, period_id, status, created_by, created_at, completed_at, notes
FROM period_close_runs WHERE company_id = @company_id AND id = @id;

-- name: LoadCloseRunForUpdate :one
SELECT id, company_id, period_id, status, created_by, created_at, completed_at, notes
FROM period_close_runs WHERE company_id = @company_id AND id = @id FOR UPDATE;

-- name: ListChecklistItems :many
SELECT id, period_close_run_id, code, label, status, assigned_to, completed_at, comment, created_at, updated_at
FROM period_close_checklist_items
WHERE period_close_run_id = $1
ORDER BY id;

-- name: UpdateChecklistStatus :one
UPDATE period_close_checklist_items
SET status = sqlc.arg(status)::period_close_checklist_status,
    comment = COALESCE(NULLIF(sqlc.arg(comment),''), comment),
    completed_at = CASE WHEN sqlc.arg(status)::period_close_checklist_status IN ('DONE','SKIPPED') THEN NOW() ELSE NULL END,
    updated_at = NOW()
WHERE id = sqlc.arg(id)
RETURNING id, period_close_run_id, code, label, status, assigned_to, completed_at, comment, created_at, updated_at;

-- name: LockChecklistItemRun :one
SELECT period_close_run_id FROM period_close_checklist_items WHERE id = $1 FOR UPDATE;

-- name: CountPendingChecklistItems :one
SELECT COUNT(*) 
FROM period_close_checklist_items
WHERE period_close_run_id = $1 AND status NOT IN ('DONE','SKIPPED');

-- name: CancelOtherCloseRuns :execrows
UPDATE period_close_runs SET status = 'CANCELLED', updated_at = NOW()
WHERE company_id = sqlc.arg(company_id) AND period_id = sqlc.arg(period_id) AND id <> sqlc.arg(run_id) AND status <> 'CANCELLED';

-- name: ResetCloseRunChecklist :exec
UPDATE period_close_checklist_items
SET status = 'PENDING', completed_at = NULL, updated_at = NOW()
WHERE period_close_run_id = sqlc.arg(run_id);

-- name: CancelCloseRun :exec
UPDATE period_close_runs
SET status = 'CANCELLED',
    notes = CONCAT_WS(E'\n', NULLIF(notes, ''), 'Dibatalkan: ' || sqlc.arg(reason)::text),
    updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: UpdateRunStatus :execrows
UPDATE period_close_runs
SET status = sqlc.arg(status)::period_close_run_status,
    completed_at = CASE WHEN sqlc.arg(status)::period_close_run_status = 'COMPLETED' THEN NOW() ELSE completed_at END,
    updated_at = NOW()
WHERE company_id = sqlc.arg(company_id) AND id = sqlc.arg(id);
