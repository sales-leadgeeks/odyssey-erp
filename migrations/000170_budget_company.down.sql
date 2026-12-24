-- The company of a budget is lost. Coming up again, a budget of an account that all
-- companies share gets one only if there is a single company. To keep them, copy the
-- table first.
--
-- Fails, and changes nothing, while two companies have a budget for the same account
-- and month, because the earlier release has room for one:
--   SELECT account_id, period_year, period_month FROM accounting_budgets GROUP BY 1, 2, 3 HAVING COUNT(*) > 1;
-- Keep the amounts of one company, run "migrate force 170" and then try again.
SET lock_timeout = '5s';
ALTER TABLE accounting_budgets
    DROP CONSTRAINT accounting_budgets_month_check,
    DROP CONSTRAINT accounting_budgets_company_account_period_key,
    ADD CONSTRAINT accounting_budgets_account_id_period_year_period_month_key UNIQUE (account_id, period_year, period_month),
    DROP COLUMN company_id;
RESET lock_timeout;
