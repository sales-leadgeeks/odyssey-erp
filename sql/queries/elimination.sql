-- name: ElimListRules :many
SELECT id, group_id, name, source_company_id, target_company_id, account_src, account_tgt, match_criteria,
       is_active, created_by, created_at, updated_at
FROM elimination_rules
WHERE source_company_id = ANY(@companies::bigint[]) AND target_company_id = ANY(@companies::bigint[])
  AND @active::bigint IN (source_company_id, target_company_id)
ORDER BY created_at DESC
LIMIT @page_limit;

-- name: ElimGroupHoldsCompanies :one
SELECT (COUNT(DISTINCT m.company_id) = 2)::bool AS holds FROM consol_members m
WHERE m.group_id = @group_id AND m.company_id IN (@source_company_id, @target_company_id);

-- name: ElimInsertRule :one
INSERT INTO elimination_rules (group_id, name, source_company_id, target_company_id, account_src, account_tgt, match_criteria, created_by)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
RETURNING id, group_id, name, source_company_id, target_company_id, account_src, account_tgt, match_criteria,
          is_active, created_by, created_at, updated_at;

-- name: ElimGetRule :one
SELECT id, group_id, name, source_company_id, target_company_id, account_src, account_tgt, match_criteria,
       is_active, created_by, created_at, updated_at
FROM elimination_rules WHERE id = $1;

-- name: CountRuns :one
SELECT COUNT(*) FROM elimination_runs er JOIN elimination_rules ru ON ru.id = er.rule_id
WHERE ru.source_company_id = ANY(@companies::bigint[]) AND ru.target_company_id = ANY(@companies::bigint[])
  AND @active::bigint IN (ru.source_company_id, ru.target_company_id);

-- name: ListRuns :many
SELECT er.id, er.period_id, er.rule_id, er.status, er.created_by, er.created_at, er.simulated_at, er.posted_at, er.journal_entry_id, er.summary,
       ru.id, ru.group_id, ru.name, ru.source_company_id, ru.target_company_id, ru.account_src, ru.account_tgt, ru.match_criteria,
       ru.is_active, ru.created_by, ru.created_at, ru.updated_at
FROM elimination_runs er
JOIN elimination_rules ru ON ru.id = er.rule_id
WHERE ru.source_company_id = ANY(@companies::bigint[]) AND ru.target_company_id = ANY(@companies::bigint[])
  AND @active::bigint IN (ru.source_company_id, ru.target_company_id)
ORDER BY
  CASE WHEN @sort_by::text = 'created_at' AND @sort_dir::text = 'asc' THEN er.created_at END ASC,
  CASE WHEN @sort_by::text = 'created_at' AND @sort_dir::text = 'desc' THEN er.created_at END DESC,
  CASE WHEN @sort_by::text = 'status' AND @sort_dir::text = 'asc' THEN er.status END ASC,
  CASE WHEN @sort_by::text = 'status' AND @sort_dir::text = 'desc' THEN er.status END DESC,
  CASE WHEN @sort_by::text = 'period_id' AND @sort_dir::text = 'asc' THEN er.period_id END ASC,
  CASE WHEN @sort_by::text = 'period_id' AND @sort_dir::text = 'desc' THEN er.period_id END DESC,
  er.created_at DESC -- Default fallback
LIMIT @page_limit OFFSET @page_offset;

-- name: InsertRun :one
INSERT INTO elimination_runs (period_id, rule_id, status, created_by)
VALUES ($1,$2,'DRAFT',$3)
RETURNING id, period_id, rule_id, status, created_by, created_at, simulated_at, posted_at, journal_entry_id, summary;

-- name: GetRun :one
SELECT er.id, er.period_id, er.rule_id, er.status, er.created_by, er.created_at, er.simulated_at, er.posted_at, er.journal_entry_id, er.summary,
       ru.id, ru.group_id, ru.name, ru.source_company_id, ru.target_company_id, ru.account_src, ru.account_tgt, ru.match_criteria,
       ru.is_active, ru.created_by, ru.created_at, ru.updated_at
FROM elimination_runs er
JOIN elimination_rules ru ON ru.id = er.rule_id
WHERE er.id = $1;

-- name: SaveRunSimulation :exec
UPDATE elimination_runs
SET status = $2,
    simulated_at = $3,
    summary = $4
WHERE id = $1;

-- name: MarkRunPosted :exec
UPDATE elimination_runs
SET status = 'POSTED',
    posted_at = $2,
    journal_entry_id = $3
WHERE id = $1;

-- name: EliminationBalance :one
-- What a company has on an account, debit less credit: within the month of a run for revenue
-- and expenses, else at its end. By the company of the lines, so that what was eliminated before
-- is taken off.
SELECT COALESCE(SUM(jl.debit - jl.credit), 0)::text AS balance
FROM elimination_runs er
JOIN accounting_periods ap ON ap.id = er.period_id
JOIN accounts acc ON acc.code = @code
JOIN journal_lines jl ON jl.account_id = acc.id AND jl.dim_company_id = @company_id::bigint
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED' AND je.date <= ap.end_date
    AND (acc.type NOT IN ('REVENUE', 'EXPENSE') OR je.date >= ap.start_date)
WHERE er.id = @run_id;

-- name: LockEliminationRule :exec
-- One posting at a time between two companies, and for either of them: several rules may
-- take off the same account, and the balances have to include what another one took.
SELECT 1 FROM companies c JOIN elimination_rules r ON c.id IN (r.source_company_id, r.target_company_id)
WHERE r.id = $1 ORDER BY c.id FOR NO KEY UPDATE OF c;

-- name: EliminationSource :one
-- Under which module and id the journal of a run was posted.
SELECT e.source_module, e.source_id FROM elimination_runs r JOIN elimination_rules u ON u.id = r.rule_id JOIN journal_entries e ON e.id = r.journal_entry_id
WHERE r.id = @run_id AND @company_id::bigint IN (u.source_company_id, u.target_company_id);

-- name: SetRunStatus :exec
UPDATE elimination_runs SET status = $2 WHERE id = $1;

-- name: LookupAccountID :one
-- The account that a company uses under a code: its own, or a shared one. There is never both.
SELECT id FROM accounts WHERE code = @code AND (company_id = @company_id::bigint OR company_id IS NULL);

-- name: ElimLoadAccountingPeriod :one
-- One of the months that ElimListRecentPeriods offers in a company: its own, or one that it does not keep.
SELECT ap.id, ap.period_id, ap.name, ap.start_date, ap.end_date
FROM accounting_periods ap
WHERE ap.id = @id AND (ap.company_id = @company_id OR NOT EXISTS (
    SELECT 1 FROM accounting_periods own WHERE own.period_id = ap.period_id AND own.company_id = @company_id));

-- name: ElimRunPeriod :one
-- The month of a run, whoever keeps it: it belongs to the two companies of the rule.
SELECT ap.id, ap.period_id, ap.name, ap.start_date, ap.end_date
FROM elimination_runs er JOIN elimination_rules u ON u.id = er.rule_id JOIN accounting_periods ap ON ap.id = er.period_id
WHERE er.id = @run_id AND @company_id::bigint IN (u.source_company_id, u.target_company_id);

-- name: ElimListRecentPeriods :many
-- An elimination is between companies, so each month once: from the company that is worked in, else from
-- whoever keeps it.
SELECT DISTINCT ON (ap.start_date, ap.period_id) ap.id, ap.period_id, p.code::text AS name, ap.start_date, ap.end_date
FROM accounting_periods ap JOIN periods p ON p.id = ap.period_id
ORDER BY ap.start_date DESC, ap.period_id, ap.company_id <> @company_id, ap.id
LIMIT @page_limit;

-- name: ElimOneCurrency :one
-- Whether two companies keep their books in the same currency.
SELECT COUNT(DISTINCT UPPER(TRIM(base_currency))) = 1 FROM companies WHERE id IN (@source::bigint, @target::bigint);
