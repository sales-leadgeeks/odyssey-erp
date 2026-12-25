-- The views of the earlier release, filled with what the ledger has now.
DROP VIEW monthly_cash_flow;
DROP VIEW monthly_results;

CREATE OR REPLACE FUNCTION analytics_aging_bucket(due_date DATE, as_of DATE)
RETURNS TEXT
LANGUAGE plpgsql
AS $$
DECLARE
    age_days INTEGER;
BEGIN
    IF due_date IS NULL OR as_of IS NULL THEN
        RETURN 'UNKNOWN';
    END IF;
    age_days := (as_of - due_date);
    IF age_days <= 30 THEN
        RETURN '0-30';
    ELSIF age_days <= 60 THEN
        RETURN '31-60';
    ELSIF age_days <= 90 THEN
        RETURN '61-90';
    ELSE
        RETURN '>90';
    END IF;
END;
$$;

CREATE MATERIALIZED VIEW mv_pl_monthly AS
SELECT
    to_char(date_trunc('month', je.date), 'YYYY-MM') AS period,
    COALESCE(jl.dim_company_id, 0) AS company_id,
    COALESCE(jl.dim_branch_id, 0) AS branch_id,
    SUM(CASE WHEN a.type = 'REVENUE' THEN jl.credit - jl.debit ELSE 0::numeric END) AS revenue,
    SUM(CASE WHEN a.type = 'EXPENSE' AND a.code >= '5000' AND a.code < '6000' THEN jl.debit - jl.credit ELSE 0::numeric END) AS cogs,
    SUM(CASE WHEN a.type = 'EXPENSE' AND NOT (a.code >= '5000' AND a.code < '6000') THEN jl.debit - jl.credit ELSE 0::numeric END) AS opex,
    SUM(CASE WHEN a.type = 'REVENUE' THEN jl.credit - jl.debit ELSE 0::numeric END)
      - SUM(CASE WHEN a.type = 'EXPENSE' THEN jl.debit - jl.credit ELSE 0::numeric END) AS net
FROM journal_lines jl
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
JOIN accounts a ON a.id = jl.account_id
GROUP BY 1, 2, 3
ORDER BY period, company_id, branch_id;

CREATE INDEX idx_mv_pl_monthly_period ON mv_pl_monthly(period);
CREATE INDEX idx_mv_pl_monthly_company_branch ON mv_pl_monthly(company_id, branch_id);

CREATE MATERIALIZED VIEW mv_cashflow_monthly AS
SELECT
    to_char(date_trunc('month', je.date), 'YYYY-MM') AS period,
    COALESCE(jl.dim_company_id, 0) AS company_id,
    COALESCE(jl.dim_branch_id, 0) AS branch_id,
    SUM(CASE WHEN a.type = 'ASSET' AND a.code LIKE '11%'
        THEN GREATEST(jl.debit - jl.credit, 0::numeric) ELSE 0::numeric END) AS cash_in,
    SUM(CASE WHEN a.type = 'ASSET' AND a.code LIKE '11%'
        THEN GREATEST(jl.credit - jl.debit, 0::numeric) ELSE 0::numeric END) AS cash_out
FROM journal_lines jl
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
JOIN accounts a ON a.id = jl.account_id
GROUP BY 1, 2, 3
ORDER BY period, company_id, branch_id;

CREATE INDEX idx_mv_cashflow_monthly_period ON mv_cashflow_monthly(period);
CREATE INDEX idx_mv_cashflow_monthly_company_branch ON mv_cashflow_monthly(company_id, branch_id);

CREATE MATERIALIZED VIEW mv_ar_aging AS
SELECT
    analytics_aging_bucket(je.date, CURRENT_DATE) AS bucket,
    COALESCE(jl.dim_company_id, 0) AS company_id,
    COALESCE(jl.dim_branch_id, 0) AS branch_id,
    CURRENT_DATE AS as_of,
    SUM(GREATEST(jl.debit - jl.credit, 0::numeric)) AS amount
FROM journal_lines jl
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
JOIN accounts a ON a.id = jl.account_id
WHERE a.type = 'ASSET' AND a.code LIKE '12%'
GROUP BY 1, 2, 3, 4
ORDER BY bucket, company_id, branch_id;

CREATE INDEX idx_mv_ar_aging_bucket ON mv_ar_aging(bucket);
CREATE INDEX idx_mv_ar_aging_company_branch ON mv_ar_aging(company_id, branch_id);

CREATE MATERIALIZED VIEW mv_ap_aging AS
SELECT
    analytics_aging_bucket(je.date, CURRENT_DATE) AS bucket,
    COALESCE(jl.dim_company_id, 0) AS company_id,
    COALESCE(jl.dim_branch_id, 0) AS branch_id,
    CURRENT_DATE AS as_of,
    SUM(GREATEST(jl.credit - jl.debit, 0::numeric)) AS amount
FROM journal_lines jl
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
JOIN accounts a ON a.id = jl.account_id
WHERE a.type = 'LIABILITY' AND a.code LIKE '21%'
GROUP BY 1, 2, 3, 4
ORDER BY bucket, company_id, branch_id;

CREATE INDEX idx_mv_ap_aging_bucket ON mv_ap_aging(bucket);
CREATE INDEX idx_mv_ap_aging_company_branch ON mv_ap_aging(company_id, branch_id);

CREATE MATERIALIZED VIEW gl_balances AS
SELECT
    a.id AS account_id,
    p.id AS period_id,
    COALESCE((
        SELECT SUM(jl.debit - jl.credit)
        FROM journal_lines jl
        JOIN journal_entries je ON je.id = jl.je_id
        WHERE jl.account_id = a.id
          AND je.date < p.start_date
          AND je.status = 'POSTED'
    ), 0) AS opening,
    COALESCE((
        SELECT SUM(jl.debit)
        FROM journal_lines jl
        JOIN journal_entries je ON je.id = jl.je_id
        WHERE jl.account_id = a.id
          AND je.period_id = p.id
          AND je.status = 'POSTED'
    ), 0) AS debit,
    COALESCE((
        SELECT SUM(jl.credit)
        FROM journal_lines jl
        JOIN journal_entries je ON je.id = jl.je_id
        WHERE jl.account_id = a.id
          AND je.period_id = p.id
          AND je.status = 'POSTED'
    ), 0) AS credit,
    COALESCE((
        SELECT SUM(jl.debit - jl.credit)
        FROM journal_lines jl
        JOIN journal_entries je ON je.id = jl.je_id
        WHERE jl.account_id = a.id
          AND je.date <= p.end_date
          AND je.status = 'POSTED'
    ), 0) AS closing
FROM accounts a
CROSS JOIN periods p
ORDER BY a.code, p.start_date;

CREATE INDEX ON gl_balances(account_id);
CREATE INDEX ON gl_balances(period_id);
