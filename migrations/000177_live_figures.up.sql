-- The analytics read the ledger itself. They had materialized views that nothing refreshed,
-- so the dashboards showed the day on which the views were made, and gl_balances had no
-- reader at all. Ageing comes from the invoices (sql/queries/aging.sql).
--
-- Eliminations and entries without a company are in the figures of no company.
--
-- Programs of the earlier release answer the analytics pages with an error from here on, so
-- start the new ones right after it. Locks: none that matter; nothing is copied.
DROP MATERIALIZED VIEW gl_balances;
DROP MATERIALIZED VIEW mv_ap_aging;
DROP MATERIALIZED VIEW mv_ar_aging;
DROP MATERIALIZED VIEW mv_cashflow_monthly;
DROP MATERIALIZED VIEW mv_pl_monthly;
DROP FUNCTION analytics_aging_bucket(DATE, DATE);

CREATE VIEW monthly_results AS
SELECT
    TO_CHAR(je.date, 'YYYY-MM') AS period,
    je.company_id,
    COALESCE(jl.dim_branch_id, 0) AS branch_id,
    SUM(CASE WHEN a.type = 'REVENUE' THEN jl.credit - jl.debit ELSE 0 END) AS revenue,
    SUM(CASE WHEN a.type = 'EXPENSE' AND a.code LIKE '5%' THEN jl.debit - jl.credit ELSE 0 END) AS cogs,
    SUM(CASE WHEN a.type = 'EXPENSE' AND a.code NOT LIKE '5%' THEN jl.debit - jl.credit ELSE 0 END) AS opex,
    SUM(jl.credit - jl.debit) AS net
FROM journal_entries je
JOIN journal_lines jl ON jl.je_id = je.id
JOIN accounts a ON a.id = jl.account_id
WHERE je.status = 'POSTED' AND je.company_id IS NOT NULL AND a.type IN ('REVENUE', 'EXPENSE')
GROUP BY 1, 2, 3;

-- What each entry adds to cash and bank accounts, or takes from them: a transfer between
-- two of them is neither.
CREATE VIEW monthly_cash_flow AS
SELECT period, company_id, branch_id, SUM(GREATEST(amount, 0)) AS cash_in, SUM(GREATEST(-amount, 0)) AS cash_out
FROM (
    SELECT TO_CHAR(je.date, 'YYYY-MM') AS period, je.company_id, COALESCE(jl.dim_branch_id, 0) AS branch_id, je.id, SUM(jl.debit - jl.credit) AS amount
    FROM journal_entries je
    JOIN journal_lines jl ON jl.je_id = je.id
    JOIN accounts a ON a.id = jl.account_id
    WHERE je.status = 'POSTED' AND je.company_id IS NOT NULL AND a.type = 'ASSET' AND a.code LIKE '11%'
    GROUP BY 1, 2, 3, 4
) entry
GROUP BY 1, 2, 3;
