SET lock_timeout='5s';
-- An earlier release would post a draft to the account for revenue, and not know where a posted one went.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_credit_notes WHERE account_id IS NOT NULL AND status<>'VOID') OR EXISTS (SELECT 1 FROM ap_debit_notes WHERE account_id IS NOT NULL AND status<>'VOID') THEN
        RAISE EXCEPTION 'there are notes on invoices from the opening balances, which the earlier release does not know; keep a copy and void the drafts first';
    END IF;
END $$;
DROP TRIGGER trg_ar_credit_note_tax_capture ON ar_credit_notes;
CREATE TRIGGER trg_ar_credit_note_tax_capture AFTER UPDATE OF status ON ar_credit_notes
FOR EACH ROW WHEN (NEW.status='POSTED' AND OLD.status='DRAFT') EXECUTE FUNCTION enqueue_posted_tax_source();
DROP TRIGGER trg_ap_debit_note_tax_capture ON ap_debit_notes;
CREATE TRIGGER trg_ap_debit_note_tax_capture AFTER UPDATE OF status ON ap_debit_notes
FOR EACH ROW WHEN (NEW.status='POSTED' AND OLD.status='DRAFT') EXECUTE FUNCTION enqueue_posted_tax_source();
ALTER TABLE ap_debit_notes DROP COLUMN account_id;
ALTER TABLE ar_credit_notes DROP COLUMN account_id;
