-- name: JournalRepeats :many
SELECT r.id, r.name, r.memo, r.day::int AS day, r.first_month, r.last_month, (r.stopped_at IS NOT NULL)::boolean AS stopped,
    (SELECT SUM(l.debit) FROM journal_repeat_lines l WHERE l.repeat_id = r.id)::numeric(16,2)::text AS total,
    COALESCE(last.je_id, 0)::bigint AS last_entry, last.month AS last_done
FROM journal_repeats r LEFT JOIN LATERAL (SELECT x.je_id, x.month FROM journal_repeat_months x WHERE x.repeat_id = r.id AND x.je_id IS NOT NULL ORDER BY x.month DESC LIMIT 1) last ON TRUE
WHERE r.company_id = @company_id ORDER BY r.stopped_at IS NOT NULL, LOWER(r.name), r.id;

-- name: JournalRepeatsDue :many
SELECT repeat_id, name::text AS name, month::date AS month, day::date AS day FROM v_journal_repeats_due WHERE company_id = @company_id ORDER BY day, name, repeat_id LIMIT 200;

-- name: JournalRepeatForUpdate :one
SELECT id, name, memo, day::int AS day, first_month, last_month, (stopped_at IS NOT NULL)::boolean AS stopped FROM journal_repeats WHERE id = @id AND company_id = @company_id FOR UPDATE;

-- name: JournalRepeatLines :many
SELECT account_id, COALESCE(department_id, 0)::bigint AS department_id, COALESCE(cost_center_id, 0)::bigint AS cost_center_id, debit::text AS debit, credit::text AS credit
FROM journal_repeat_lines WHERE repeat_id = @repeat_id AND company_id = @company_id ORDER BY id;

-- name: AddJournalRepeat :one
INSERT INTO journal_repeats (company_id, name, memo, day, first_month, last_month, created_by) VALUES (@company_id, @name, @memo, @day::int, @first_month, @last_month, @created_by) RETURNING id;

-- name: CopyLinesToJournalRepeat :execrows
-- The lines of an entry are those of its repetition from now on.
WITH gone AS (DELETE FROM journal_repeat_lines o WHERE o.repeat_id = @repeat_id AND o.company_id = @company_id)
INSERT INTO journal_repeat_lines (company_id, repeat_id, account_id, department_id, cost_center_id, debit, credit)
SELECT @company_id, @repeat_id, l.account_id, l.department_id, l.cost_center_id, l.debit, l.credit FROM journal_lines l WHERE l.je_id = @je_id AND (l.debit > 0 OR l.credit > 0) ORDER BY l.id;

-- name: ChangeJournalRepeat :exec
UPDATE journal_repeats SET name = @name, day = @day::int, last_month = @last_month WHERE id = @id AND company_id = @company_id;

-- name: StopJournalRepeat :exec
UPDATE journal_repeats SET stopped_at = CASE WHEN @stop::boolean THEN NOW() END WHERE id = @id AND company_id = @company_id;

-- name: SkipStoppedMonths :exec
-- Nothing waits for the months in which a repetition was stopped.
INSERT INTO journal_repeat_months (company_id, repeat_id, month, skipped, decided_by)
SELECT r.company_id, r.id, g::date, 'Dihentikan / Stopped', @decided_by::bigint
FROM journal_repeats r CROSS JOIN LATERAL generate_series(GREATEST(DATE_TRUNC('month', r.stopped_at AT TIME ZONE CURRENT_SETTING('TimeZone')) + INTERVAL '1 month', r.first_month), DATE_TRUNC('month', CURRENT_DATE) - INTERVAL '1 month', INTERVAL '1 month') g
WHERE r.id = @id AND r.company_id = @company_id AND r.stopped_at IS NOT NULL
ON CONFLICT DO NOTHING;

-- name: JournalRepeatMonthDue :one
SELECT day::date AS day FROM v_journal_repeats_due WHERE repeat_id = @repeat_id AND company_id = @company_id AND month = @month::date;

-- name: SettleJournalRepeatMonth :exec
-- Takes the place of an entry that was voided.
INSERT INTO journal_repeat_months (company_id, repeat_id, month, je_id, skipped, decided_by) VALUES (@company_id, @repeat_id, @month, sqlc.narg(je_id), sqlc.narg(skipped), @decided_by)
ON CONFLICT (repeat_id, month) DO UPDATE SET je_id = EXCLUDED.je_id, skipped = EXCLUDED.skipped, decided_by = EXCLUDED.decided_by, decided_at = NOW();

-- name: PeriodOfDay :one
SELECT COALESCE(ledger_period_of(@company_id::bigint, @day::date), 0)::bigint AS period_id;

-- name: JournalEntryNames :one
SELECT p.code AS period, COALESCE(NULLIF(u.name, ''), u.email, '')::text AS posted_by, COALESCE(x.repeat_id, 0)::bigint AS repeat_id, COALESCE(r.name, '')::text AS repeat_name
FROM journal_entries e JOIN periods p ON p.id = e.period_id LEFT JOIN users u ON u.id = e.posted_by LEFT JOIN journal_repeat_months x ON x.je_id = e.id LEFT JOIN journal_repeats r ON r.id = x.repeat_id WHERE e.id = @id AND (e.company_id = @company_id::bigint OR e.company_id IS NULL); -- old ones that lead to none

-- name: JournalLineNames :many
SELECT l.id, a.code, a.name, COALESCE(d.name, '')::text AS department, COALESCE(c.name, '')::text AS cost_center
FROM journal_lines l JOIN accounts a ON a.id = l.account_id LEFT JOIN departments d ON d.id = l.department_id LEFT JOIN cost_centers c ON c.id = l.cost_center_id WHERE l.je_id = @je_id;
