-- A payment can name the bank account through which the money went. Payments of before keep the account of all
-- payments, which the mapping names; those that a provider made know theirs through the movement of the bank.
ALTER TABLE bank_accounts ADD CONSTRAINT bank_accounts_company_key UNIQUE (company_id, id);
ALTER TABLE ar_payments ADD COLUMN bank_account_id BIGINT, ADD CONSTRAINT ar_payments_bank_account_fkey FOREIGN KEY (company_id, bank_account_id) REFERENCES bank_accounts (company_id, id);
ALTER TABLE ap_payments ADD COLUMN bank_account_id BIGINT, ADD CONSTRAINT ap_payments_bank_account_fkey FOREIGN KEY (company_id, bank_account_id) REFERENCES bank_accounts (company_id, id);
CREATE INDEX idx_ar_payments_bank_account ON ar_payments (bank_account_id) WHERE bank_account_id IS NOT NULL;
CREATE INDEX idx_ap_payments_bank_account ON ap_payments (bank_account_id) WHERE bank_account_id IS NOT NULL;
UPDATE ap_payments p SET bank_account_id = t.bank_account_id
FROM payment_settlement_effect_links l
    JOIN payment_settlement_effect_links m ON m.company_id = l.company_id AND m.effect_key = l.effect_key AND m.entity_type = 'bank_transaction'
    JOIN bank_transactions t ON t.id::text = m.entity_id
    JOIN bank_accounts b ON b.id = t.bank_account_id
WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text AND l.company_id = p.company_id AND b.company_id = p.company_id;
-- After a step back, those that named one know it from the movement that they made.
UPDATE ap_payments p SET bank_account_id = t.bank_account_id
FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id
WHERE p.bank_account_id IS NULL AND b.company_id = p.company_id AND t.id = uuid_generate_v5(uuid_nil(), 'bank movement:ap:' || p.id);
UPDATE ar_payments p SET bank_account_id = t.bank_account_id
FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id
WHERE p.bank_account_id IS NULL AND b.company_id = p.company_id AND t.id = uuid_generate_v5(uuid_nil(), 'bank movement:ar:' || p.id);

-- What is on bank accounts in foreign currencies is revalued as well. Their account may be empty and carry a rest.
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_kind_check, DROP CONSTRAINT fx_revaluation_lines_amount_check;
ALTER TABLE fx_revaluation_lines
    ADD CONSTRAINT fx_revaluation_lines_kind_check CHECK (kind IN ('AR_INVOICE', 'AP_INVOICE', 'AR_CREDIT', 'AP_CREDIT', 'BANK')),
    ADD CONSTRAINT fx_revaluation_lines_amount_check CHECK ((amount <> 0 OR kind = 'BANK') AND amount <> 'NaN');
