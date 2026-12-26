-- What people need who keep bank accounts of suppliers and payment batches on pages: the name that the bank knows the
-- account by, why something was refused or sent back, who added a payment, and the file as it went to the bank, to fetch it
-- once more.
-- The new columns are empty for what exists: the name of the supplier stands in for the holder, and batches that were
-- exported before have no file. Constant defaults, so the tables are locked for a moment only.
ALTER TABLE treasury_supplier_bank_accounts
    ADD COLUMN holder VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN note TEXT NOT NULL DEFAULT '';
ALTER TABLE treasury_payment_batches
    ADD COLUMN note TEXT NOT NULL DEFAULT '',
    ADD COLUMN exported_file BYTEA;
-- Who added a payment to a batch, and so does not approve or send it. Nobody knows that of earlier ones; the proposer
-- of the batch answers for them, as before.
ALTER TABLE treasury_payment_batch_items ADD COLUMN added_by BIGINT;
CREATE INDEX idx_treasury_supplier_bank_accounts_supplier ON treasury_supplier_bank_accounts (company_id, supplier_id);
CREATE INDEX idx_treasury_payment_batch_items_batch ON treasury_payment_batch_items (batch_id);
