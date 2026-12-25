-- name: MonthlyPL :many
SELECT m.period,
       m.company_id,
       m.branch_id,
       m.revenue::double precision AS revenue,
       m.cogs::double precision AS cogs,
       m.opex::double precision AS opex,
       m.net::double precision AS net
FROM monthly_results m
WHERE m.period BETWEEN sqlc.arg(from_period) AND sqlc.arg(to_period)
  AND m.company_id = sqlc.arg(company_id)::bigint
  AND (sqlc.narg(branch_id)::bigint IS NULL OR m.branch_id = sqlc.narg(branch_id)::bigint)
ORDER BY m.period;

-- name: MonthlyCashflow :many
SELECT m.period,
       m.company_id,
       m.branch_id,
       m.cash_in::double precision AS cash_in,
       m.cash_out::double precision AS cash_out
FROM monthly_cash_flow m
WHERE m.period BETWEEN sqlc.arg(from_period) AND sqlc.arg(to_period)
  AND m.company_id = sqlc.arg(company_id)::bigint
  AND (sqlc.narg(branch_id)::bigint IS NULL OR m.branch_id = sqlc.narg(branch_id)::bigint)
ORDER BY m.period;

-- name: KpiSummary :one
WITH pl AS (
  SELECT
    COALESCE(SUM(m.net)::double precision, 0) AS net_profit,
    COALESCE(SUM(m.revenue)::double precision, 0) AS revenue,
    COALESCE(SUM(m.opex)::double precision, 0) AS opex,
    COALESCE(SUM(m.cogs)::double precision, 0) AS cogs
  FROM monthly_results m
  WHERE m.period = sqlc.arg(period)
    AND m.company_id = sqlc.arg(company_id)::bigint
    AND (sqlc.narg(branch_id)::bigint IS NULL OR m.branch_id = sqlc.narg(branch_id)::bigint)
), cash AS (
  SELECT
    COALESCE(SUM(m.cash_in)::double precision, 0) AS cash_in,
    COALESCE(SUM(m.cash_out)::double precision, 0) AS cash_out
  FROM monthly_cash_flow m
  WHERE m.period = sqlc.arg(period)
    AND m.company_id = sqlc.arg(company_id)::bigint
    AND (sqlc.narg(branch_id)::bigint IS NULL OR m.branch_id = sqlc.narg(branch_id)::bigint)
)
SELECT
  pl.net_profit,
  pl.revenue,
  pl.opex,
  pl.cogs,
  cash.cash_in,
  cash.cash_out
FROM pl
CROSS JOIN cash;
