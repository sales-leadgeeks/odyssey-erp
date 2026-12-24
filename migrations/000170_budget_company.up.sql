-- A budget belongs to a company. Until now there was one amount for an account and
-- month in the whole installation, shown to every company that uses the account.
--
-- Rows get the company of their account, or the only company there is. The others stay
-- without one and are shown to nobody; this lists them, and the pages under
-- /accounting/budgets take the amounts for each company:
--   SELECT a.code, a.name, b.period_year, b.period_month, b.amount FROM accounting_budgets b JOIN accounts a ON a.id = b.account_id
--     WHERE b.company_id IS NULL ORDER BY 1, 3, 4;
-- v0.10-core has no such page. There an operator writes the amount of each company:
--   INSERT INTO accounting_budgets (company_id, account_id, period_year, period_month, amount) VALUES (<company>, <account>, 2026, 1, 1000);
-- Before the upgrade the same rows are those WHERE a.company_id IS NULL AND (SELECT COUNT(*) FROM companies) > 1.
--
-- Locks: accounting_budgets while it runs, for a moment. After 5 seconds of waiting the
-- migration gives up and has changed nothing; run "migrate force 169" and then the
-- migration again.
SET lock_timeout = '5s';
ALTER TABLE accounting_budgets ADD COLUMN company_id BIGINT REFERENCES companies (id) ON DELETE CASCADE;
UPDATE accounting_budgets b SET company_id = a.company_id FROM accounts a WHERE a.id = b.account_id AND a.company_id IS NOT NULL;
UPDATE accounting_budgets SET company_id = (SELECT id FROM companies) WHERE company_id IS NULL AND (SELECT COUNT(*) FROM companies) = 1;
ALTER TABLE accounting_budgets
    DROP CONSTRAINT accounting_budgets_account_id_period_year_period_month_key,
    ADD CONSTRAINT accounting_budgets_company_account_period_key UNIQUE (company_id, account_id, period_year, period_month),
    ADD CONSTRAINT accounting_budgets_month_check CHECK (period_month BETWEEN 1 AND 12) NOT VALID;
RESET lock_timeout;
