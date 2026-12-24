-- name: GetGroup :one
SELECT name, reporting_currency FROM consol_groups WHERE id = $1;

-- name: Members :many
SELECT cm.company_id, c.name, cm.enabled
FROM consol_members cm
JOIN companies c ON c.id = cm.company_id
WHERE cm.group_id = $1
ORDER BY c.name;

-- name: MemberCurrencies :many
SELECT cm.company_id, c.base_currency::text AS currency
FROM consol_members cm
JOIN companies c ON c.id = cm.company_id
WHERE cm.group_id = $1 AND cm.enabled;

-- name: ConsolGroupsOf :many
-- The groups whose members are all among the companies, one of them being current.
SELECT g.id, g.name
FROM consol_groups g
JOIN consol_members cm ON cm.group_id = g.id AND cm.enabled
GROUP BY g.id
HAVING BOOL_AND(cm.company_id = ANY(@companies::bigint[])) AND BOOL_OR(cm.company_id = @current::bigint)
ORDER BY g.name, g.id;

-- name: ListGroupIDs :many
SELECT id FROM consol_groups ORDER BY id;

-- name: ActiveConsolidationPeriod :one
-- The period marked for consolidation, or the latest one that has begun:
-- nothing in the application sets the mark.
SELECT TO_CHAR(start_date, 'YYYY-MM')::text AS month FROM periods
WHERE status = 'OPEN_CONSOL' OR start_date <= CURRENT_DATE
ORDER BY (status = 'OPEN_CONSOL') DESC, start_date DESC
LIMIT 1;

-- name: ConsolAmounts :many
-- What the members have in each group account, debit less credit, in their own currency.
-- Without from_date it is the balance on to_date.
WITH amounts AS (
    SELECT am.group_account_id, cm.company_id, SUM(jl.debit - jl.credit) AS amount
    FROM consol_members cm
    JOIN journal_lines jl ON jl.dim_company_id = cm.company_id
    JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED' AND je.date <= @to_date::date
        AND (sqlc.narg(from_date)::date IS NULL OR je.date >= sqlc.narg(from_date)::date)
    JOIN account_map am ON am.group_id = cm.group_id AND am.company_id = cm.company_id AND am.local_account_id = jl.account_id
    WHERE cm.group_id = @group_id AND cm.enabled
    GROUP BY am.group_account_id, cm.company_id
)
SELECT ga.id, ga.code, ga.name, ga.type, SUM(x.amount)::float8 AS amount,
    JSONB_AGG(JSONB_BUILD_OBJECT('company_id', c.id, 'company_name', c.name, 'local_ccy_amt', x.amount) ORDER BY c.name, c.id) AS members
FROM amounts x
JOIN consol_group_accounts ga ON ga.id = x.group_account_id
JOIN companies c ON c.id = x.company_id
GROUP BY ga.id
ORDER BY ga.code;

-- name: ConsolUnmapped :many
-- Accounts with a balance on to_date, or movements since from_date, that no group account
-- takes in: the statements lack them.
SELECT c.name AS company, a.code, a.name, SUM(jl.debit - jl.credit)::float8 AS amount, COUNT(*) OVER () AS total
FROM consol_members cm
JOIN companies c ON c.id = cm.company_id
JOIN journal_lines jl ON jl.dim_company_id = cm.company_id
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED' AND je.date <= @to_date::date
    AND (sqlc.narg(from_date)::date IS NULL OR je.date >= sqlc.narg(from_date)::date)
JOIN accounts a ON a.id = jl.account_id
LEFT JOIN account_map am ON am.group_id = cm.group_id AND am.company_id = cm.company_id AND am.local_account_id = jl.account_id
WHERE cm.group_id = @group_id AND cm.enabled AND am.id IS NULL
    AND (NOT @result_only::boolean OR a.type IN ('REVENUE', 'EXPENSE'))
GROUP BY c.id, a.id
HAVING SUM(jl.debit - jl.credit) <> 0
ORDER BY c.name, a.code
LIMIT 10;

-- name: FxRateForPeriod :one
SELECT average_rate, closing_rate FROM fx_rates WHERE as_of_date = $1 AND pair = $2 LIMIT 1;

-- name: UpsertFxRate :exec
INSERT INTO fx_rates (as_of_date, pair, average_rate, closing_rate)
VALUES ($1, $2, $3, $4)
ON CONFLICT (as_of_date, pair)
DO UPDATE SET average_rate = EXCLUDED.average_rate, closing_rate = EXCLUDED.closing_rate;
