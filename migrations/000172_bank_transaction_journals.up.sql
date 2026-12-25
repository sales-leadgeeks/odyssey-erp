-- What bank statements need to count every payment once.
--
-- same_as: the row of a statement whose money another transaction of the account counts
-- already. One entry is matched with one row at most.
-- bank_statement_id: the worksheet that an import made, so that both can be undone.
-- The amounts of the worksheet get the size of those of the transactions.
--
-- Reconciling a bank transaction erased the number of its journal. The ledger and the
-- settlements still know which one it was, so it is put back. Nothing is guessed: rows
-- without such a link stay as they are.
--
-- Read-only, before or after the upgrade:
-- Reconciled transactions without a journal. Those that came with a statement can be
-- right, when another document recorded the money:
--   SELECT b.company_id, b.name, t.date, t.amount, t.description, t.import_run_id FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id
--     WHERE t.status = 'RECONCILED' AND t.gl_journal_id IS NULL ORDER BY 1, 2, 3;
-- Small amounts from CSV files. The importer read 1,000.50 as 1.00, so compare them with
-- the statement of the bank:
--   SELECT b.company_id, b.name, r.filename, t.date, t.amount, t.description FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id
--     JOIN statement_import_runs r ON r.id = t.import_run_id WHERE ABS(t.amount) < 1000 ORDER BY 1, 2, 4;
--
-- Locks: writes to bank_transactions wait while its rows are repaired and its indexes are
-- built, some twenty to forty seconds for 400,000 rows; reading goes on. The changes of the tables come
-- last, because they shut out readers as well, for a moment. Apply it before the new
-- programs start. An old program that still runs can erase a journal number again; the
-- first two statements may be repeated afterwards.
--
-- Rows of files lose the fingerprint of the earlier release, which only told a file from
-- itself. From now on a fingerprint on such a row is that of the feed that recognised it.
-- A program of the earlier release that still runs would therefore take in a file without
-- references once more.
UPDATE bank_transactions t SET gl_journal_id = l.je_id, updated_at = NOW()
FROM source_links l
WHERE t.gl_journal_id IS NULL AND l.module = 'FINANCE.BANKING' AND l.ref_id = t.id;

UPDATE bank_transactions t SET gl_journal_id = j.id, updated_at = NOW()
FROM payment_settlement_effect_links own
    JOIN payment_settlement_effect_links posted ON posted.company_id = own.company_id AND posted.effect_key = own.effect_key AND posted.link_type = 'settlement.gl_journal'
    JOIN journal_entries j ON j.id::text = posted.entity_id
WHERE t.gl_journal_id IS NULL AND own.link_type = 'settlement.bank_transaction' AND own.entity_id = t.id::text;

UPDATE bank_transactions t SET fingerprint = NULL
FROM statement_import_runs r
WHERE r.id = t.import_run_id AND t.fingerprint IS NOT NULL AND r.filename NOT LIKE 'feed\_sync\_run\_%';

CREATE INDEX idx_bank_transactions_money ON bank_transactions(bank_account_id, amount, date);
CREATE INDEX idx_bank_transactions_import_run ON bank_transactions(import_run_id) WHERE import_run_id IS NOT NULL;

ALTER TABLE bank_transactions ADD COLUMN same_as UUID REFERENCES bank_transactions(id);
CREATE UNIQUE INDEX uq_bank_transactions_same_as ON bank_transactions(same_as) WHERE same_as IS NOT NULL;
ALTER TABLE statement_import_runs ADD COLUMN bank_statement_id BIGINT REFERENCES bank_statements(id) ON DELETE SET NULL;
ALTER TABLE bank_statement_lines ALTER COLUMN amount TYPE NUMERIC(15,2);
