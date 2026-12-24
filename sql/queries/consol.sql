-- name: FindPeriodID :one
SELECT id FROM periods WHERE code = $1;

-- name: GetGroup :one
SELECT name, reporting_currency FROM consol_groups WHERE id = $1;

-- name: Members :many
SELECT cm.company_id, c.name, cm.enabled
FROM consol_members cm
JOIN companies c ON c.id = cm.company_id
WHERE cm.group_id = $1
ORDER BY c.name;

-- name: MemberCurrencies :many
SELECT cm.company_id, 'IDR'::text as currency
FROM consol_members cm
JOIN companies c ON c.id = cm.company_id
WHERE cm.group_id = $1;

-- mv_consol_balances is a materialized view: it can only be rebuilt whole.
-- name: RefreshConsolBalances :exec
REFRESH MATERIALIZED VIEW mv_consol_balances;

-- name: ListGroupIDs :many
SELECT id FROM consol_groups ORDER BY id;

-- name: ActiveConsolidationPeriod :one
-- The period marked for consolidation, or the latest one that has begun:
-- nothing in the application sets the mark.
SELECT code FROM periods
WHERE status = 'OPEN_CONSOL' OR start_date <= CURRENT_DATE
ORDER BY (status = 'OPEN_CONSOL') DESC, start_date DESC
LIMIT 1;

-- name: Balances :many
SELECT mv.group_account_id,
       ga.code,
       ga.name,
       mv.local_ccy_amt::float8 AS local_ccy_amt,
       mv.group_ccy_amt::float8 AS group_ccy_amt,
       mv.members
FROM mv_consol_balances mv
JOIN consol_group_accounts ga ON ga.id = mv.group_account_id
WHERE mv.group_id = $1 AND mv.period_id = $2
ORDER BY ga.code;

-- name: ConsolBalancesByType :many
SELECT
    mv.group_account_id,
    ga.code,
    ga.name,
    ga.type,
    mv.local_ccy_amt::float8 AS local_ccy_amt,
    mv.group_ccy_amt::float8 AS group_ccy_amt,
    mv.members
FROM mv_consol_balances mv
JOIN consol_group_accounts ga ON ga.id = mv.group_account_id
WHERE mv.group_id = $1 AND mv.period_id = $2
ORDER BY ga.code;

-- name: FxRateForPeriod :one
SELECT average_rate, closing_rate FROM fx_rates WHERE as_of_date = $1 AND pair = $2 LIMIT 1;

-- name: UpsertFxRate :exec
INSERT INTO fx_rates (as_of_date, pair, average_rate, closing_rate)
VALUES ($1, $2, $3, $4)
ON CONFLICT (as_of_date, pair)
DO UPDATE SET average_rate = EXCLUDED.average_rate, closing_rate = EXCLUDED.closing_rate;
