-- The entries stay in the ledger; what they were for is lost with the columns.
DROP INDEX idx_hr_expense_claims_payment;
ALTER TABLE hr_expense_claims
    DROP CONSTRAINT hr_expense_claims_posted,
    DROP COLUMN payment_id, DROP COLUMN payable_account_id, DROP COLUMN posting, DROP COLUMN posted_by, DROP COLUMN posted_on;
DROP TABLE expense_payments;
DROP TABLE expense_categories;
DROP TABLE expense_settings;

DELETE FROM permissions WHERE name = 'hr.expense.pay' AND description = 'Post and pay approved expense claims of other people';
