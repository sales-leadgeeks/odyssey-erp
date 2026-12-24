-- name: ListBudgetsByPeriod :many
SELECT * FROM accounting_budgets
WHERE company_id = sqlc.arg(company_id)::bigint AND period_year = sqlc.arg(period_year) AND period_month = sqlc.arg(period_month);
