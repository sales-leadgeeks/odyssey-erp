-- Loses the holders, the notes and the exported files.
DROP INDEX idx_treasury_payment_batch_items_batch;
DROP INDEX idx_treasury_supplier_bank_accounts_supplier;
ALTER TABLE treasury_payment_batches DROP COLUMN exported_file, DROP COLUMN note;
ALTER TABLE treasury_supplier_bank_accounts DROP COLUMN note, DROP COLUMN holder;
