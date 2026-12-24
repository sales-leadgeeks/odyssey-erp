-- Reconciling a bank transaction erased the number of its journal. The ledger and the
-- settlements still know which one it was, so it is put back. Nothing is guessed: rows
-- without such a link stay as they are.
--
-- Read-only, before or after the upgrade: reconciled transactions without a journal. Those
-- that came with a statement can be right, when another document recorded the money:
--   SELECT b.company_id, b.name, t.date, t.amount, t.description, t.import_run_id FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id
--     WHERE t.status = 'RECONCILED' AND t.gl_journal_id IS NULL ORDER BY 1, 2, 3;
--
-- Locks: the rows it changes. There is no schema change, so the order of migration and
-- programs does not matter; run it after the programs have been replaced to catch the
-- last rows, or run the two statements again.
UPDATE bank_transactions t SET gl_journal_id = l.je_id, updated_at = NOW()
FROM source_links l
WHERE t.gl_journal_id IS NULL AND l.module = 'FINANCE.BANKING' AND l.ref_id = t.id;

UPDATE bank_transactions t SET gl_journal_id = j.id, updated_at = NOW()
FROM payment_settlement_effect_links own
    JOIN payment_settlement_effect_links posted ON posted.company_id = own.company_id AND posted.effect_key = own.effect_key AND posted.link_type = 'settlement.gl_journal'
    JOIN journal_entries j ON j.id::text = posted.entity_id
WHERE t.gl_journal_id IS NULL AND own.link_type = 'settlement.bank_transaction' AND own.entity_id = t.id::text;
