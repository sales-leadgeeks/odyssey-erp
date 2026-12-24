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
-- What the companies of a statement have in each group account, debit less credit, in their
-- own currency. Without from_date it is the balance on to_date. An entry between companies,
-- such as an elimination, counts only when all of them are in the statement.
WITH booked AS MATERIALIZED (
    SELECT jl.dim_company_id AS company_id, jl.account_id, SUM(jl.debit - jl.credit) AS amount
    FROM journal_lines jl
    JOIN journal_entries je ON je.id = jl.je_id
    WHERE jl.dim_company_id = ANY(@companies::bigint[]) AND je.status = 'POSTED' AND je.date <= @to_date::date
        AND (sqlc.narg(from_date)::date IS NULL OR je.date >= sqlc.narg(from_date)::date)
        AND (je.company_id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM journal_lines o WHERE o.je_id = je.id AND o.dim_company_id <> ALL(@companies::bigint[])))
    GROUP BY jl.dim_company_id, jl.account_id
), amounts AS (
    SELECT am.group_account_id, b.company_id, SUM(b.amount) AS amount
    FROM booked b
    JOIN account_map am ON am.group_id = @group_id AND am.company_id = b.company_id AND am.local_account_id = b.account_id
    GROUP BY am.group_account_id, b.company_id
)
SELECT ga.id, ga.code, ga.name, ga.type, SUM(x.amount)::float8 AS amount,
    JSONB_AGG(JSONB_BUILD_OBJECT('company_id', c.id, 'company_name', c.name, 'local_ccy_amt', x.amount) ORDER BY c.name, c.id) AS members
FROM amounts x
JOIN consol_group_accounts ga ON ga.id = x.group_account_id
JOIN companies c ON c.id = x.company_id
GROUP BY ga.id
ORDER BY ga.code;

-- name: ConsolUnmapped :many
-- The accounts among the same amounts that no group account takes in: the statement lacks
-- them.
WITH booked AS MATERIALIZED (
    SELECT jl.dim_company_id AS company_id, jl.account_id, SUM(jl.debit - jl.credit) AS amount
    FROM journal_lines jl
    JOIN journal_entries je ON je.id = jl.je_id
    WHERE jl.dim_company_id = ANY(@companies::bigint[]) AND je.status = 'POSTED' AND je.date <= @to_date::date
        AND (sqlc.narg(from_date)::date IS NULL OR je.date >= sqlc.narg(from_date)::date)
        AND (je.company_id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM journal_lines o WHERE o.je_id = je.id AND o.dim_company_id <> ALL(@companies::bigint[])))
    GROUP BY jl.dim_company_id, jl.account_id
)
SELECT c.name AS company, a.code, a.name, b.amount::float8 AS amount, COUNT(*) OVER () AS total
FROM booked b
JOIN companies c ON c.id = b.company_id
JOIN accounts a ON a.id = b.account_id
LEFT JOIN account_map am ON am.group_id = @group_id AND am.company_id = b.company_id AND am.local_account_id = b.account_id
WHERE b.amount <> 0 AND am.id IS NULL AND (NOT @result_only::boolean OR a.type IN ('REVENUE', 'EXPENSE'))
ORDER BY c.name, a.code
LIMIT 10;

-- name: ConsolWithoutCompany :one
-- Posted entries that do not say whose they are, so no statement of a group has them.
SELECT COUNT(*) FROM journal_entries je
WHERE je.company_id IS NULL AND je.status = 'POSTED' AND je.date <= @to_date::date
    AND EXISTS (SELECT 1 FROM journal_lines jl WHERE jl.je_id = je.id AND jl.dim_company_id IS NULL);

-- name: FxRateForPeriod :one
SELECT average_rate, closing_rate FROM fx_rates WHERE as_of_date = $1 AND pair = $2 LIMIT 1;

-- name: UpsertFxRate :exec
INSERT INTO fx_rates (as_of_date, pair, average_rate, closing_rate)
VALUES ($1, $2, $3, $4)
ON CONFLICT (as_of_date, pair)
DO UPDATE SET average_rate = EXCLUDED.average_rate, closing_rate = EXCLUDED.closing_rate;
