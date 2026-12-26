-- Revaluations of bank accounts stay in the ledger. The release before does not know their lines.
DELETE FROM fx_revaluation_lines WHERE kind = 'BANK';
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_kind_check, DROP CONSTRAINT fx_revaluation_lines_amount_check;
ALTER TABLE fx_revaluation_lines
    ADD CONSTRAINT fx_revaluation_lines_kind_check CHECK (kind IN ('AR_INVOICE', 'AP_INVOICE', 'AR_CREDIT', 'AP_CREDIT')),
    ADD CONSTRAINT fx_revaluation_lines_amount_check CHECK (amount <> 0 AND amount <> 'NaN');
ALTER TABLE ap_payments DROP COLUMN bank_account_id;
ALTER TABLE ar_payments DROP COLUMN bank_account_id;
ALTER TABLE bank_accounts DROP CONSTRAINT bank_accounts_company_key;
