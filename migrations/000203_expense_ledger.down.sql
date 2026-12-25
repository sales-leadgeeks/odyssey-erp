-- The earlier release knows neither postings nor payments. After another upgrade the numbers would start again
-- and meet the entries that are in the ledger.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM expense_payments) OR EXISTS (SELECT 1 FROM hr_expense_claims WHERE posting > 0 OR settled_at IS NOT NULL) THEN
        RAISE EXCEPTION 'expense claims were posted, paid or settled, which the earlier release does not know';
    END IF;
END $$;
DROP INDEX idx_hr_expense_claims_settled;
DROP INDEX idx_hr_expense_claims_payment;
ALTER TABLE hr_expense_claims
    DROP CONSTRAINT hr_expense_claims_posted,
    DROP COLUMN settled_note, DROP COLUMN settled_by, DROP COLUMN settled_at, DROP COLUMN payment_id, DROP COLUMN payable_account_id, DROP COLUMN posting, DROP COLUMN posted_by, DROP COLUMN posted_on;
DROP TABLE expense_payments;
DROP TABLE expense_categories;
DROP TABLE expense_settings;

DELETE FROM permissions WHERE name = 'hr.expense.pay' AND description = 'Post and pay approved expense claims of other people';
