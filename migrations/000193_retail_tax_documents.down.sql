-- Tax documents are never deleted, so this stops while there are some for tickets.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM tax_documents WHERE source_type IN ('POS_TICKET', 'POS_REFUND')) THEN
        RAISE EXCEPTION 'tickets have tax documents, which the earlier release does not know';
    END IF;
END $$;
DROP TRIGGER trg_pos_ticket_tax_capture ON pos_tickets;
DROP FUNCTION enqueue_pos_ticket_tax_capture();
DELETE FROM tax_capture_outbox WHERE source_type IN ('POS_TICKET', 'POS_REFUND');
ALTER TABLE tax_capture_outbox DROP CONSTRAINT tax_capture_outbox_source_type_check;
ALTER TABLE tax_capture_outbox ADD CONSTRAINT tax_capture_outbox_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE', 'AP_PAYMENT'));
ALTER TABLE tax_documents DROP CONSTRAINT tax_documents_source_type_check;
ALTER TABLE tax_documents ADD CONSTRAINT tax_documents_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE'));
ALTER TABLE company_tax_identities DROP COLUMN retail_in_total;
ALTER TABLE pos_tickets DROP COLUMN completed_at;
