-- The journal numbers that were put back belong there in every release and stay. Rows that
-- were matched with an entry count again: the earlier release knows no such rows.
-- It also told the rows of a file by a fingerprint that they no longer have, so there it
-- would take in once more what was imported before.
ALTER TABLE bank_statement_lines ALTER COLUMN amount TYPE NUMERIC(14,2); -- fails when an amount needs the larger size
ALTER TABLE statement_import_runs DROP COLUMN bank_statement_id;
DROP INDEX idx_bank_transactions_import_run;
DROP INDEX idx_bank_transactions_money;
UPDATE bank_transactions SET status = 'PENDING' WHERE same_as IS NOT NULL;
ALTER TABLE bank_transactions DROP COLUMN same_as;
