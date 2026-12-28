-- Credit and debit notes come of goods that went back. An invoice from the opening balances has no lines, so a note on it is
-- an amount with a reason, and somebody chooses the account that it goes to. Its tax is the business of the old books.
SET lock_timeout='5s';
ALTER TABLE ar_credit_notes ADD COLUMN account_id BIGINT REFERENCES accounts(id),
    ADD CONSTRAINT ar_credit_notes_by_amount CHECK (account_id IS NULL OR (tax_amount=0 AND return_delivery_order_id IS NULL AND reason<>''));
ALTER TABLE ap_debit_notes ADD COLUMN account_id BIGINT REFERENCES accounts(id),
    ADD CONSTRAINT ap_debit_notes_by_amount CHECK (account_id IS NULL OR (tax_amount=0 AND goods_return_grn_id IS NULL AND reason<>''));

DROP TRIGGER trg_ar_credit_note_tax_capture ON ar_credit_notes;
CREATE TRIGGER trg_ar_credit_note_tax_capture AFTER UPDATE OF status ON ar_credit_notes
FOR EACH ROW WHEN (NEW.status='POSTED' AND OLD.status='DRAFT' AND NEW.account_id IS NULL) EXECUTE FUNCTION enqueue_posted_tax_source();
DROP TRIGGER trg_ap_debit_note_tax_capture ON ap_debit_notes;
CREATE TRIGGER trg_ap_debit_note_tax_capture AFTER UPDATE OF status ON ap_debit_notes
FOR EACH ROW WHEN (NEW.status='POSTED' AND OLD.status='DRAFT' AND NEW.account_id IS NULL) EXECUTE FUNCTION enqueue_posted_tax_source();
