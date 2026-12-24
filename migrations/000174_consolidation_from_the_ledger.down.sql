DROP INDEX idx_journal_lines_company;

CREATE MATERIALIZED VIEW mv_consol_balances AS
WITH base AS (
    SELECT
        je.period_id,
        cm.group_id,
        am.group_account_id,
        cm.company_id,
        SUM(jl.debit - jl.credit) AS local_amt
    FROM journal_lines jl
    JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
    JOIN consol_members cm ON cm.company_id = jl.dim_company_id AND cm.enabled
    JOIN account_map am ON am.group_id = cm.group_id
        AND am.company_id = cm.company_id
        AND am.local_account_id = jl.account_id
    GROUP BY je.period_id, cm.group_id, am.group_account_id, cm.company_id
)
SELECT
    b.period_id,
    b.group_id,
    b.group_account_id,
    SUM(b.local_amt) AS local_ccy_amt,
    SUM(b.local_amt) AS group_ccy_amt,
    jsonb_agg(
        jsonb_build_object(
            'company_id', b.company_id,
            'local_ccy_amt', b.local_amt
        )
        ORDER BY b.company_id
    ) AS members
FROM base b
GROUP BY b.period_id, b.group_id, b.group_account_id;

CREATE INDEX idx_mv_consol_balances_period ON mv_consol_balances(period_id);
CREATE INDEX idx_mv_consol_balances_group ON mv_consol_balances(group_id);
