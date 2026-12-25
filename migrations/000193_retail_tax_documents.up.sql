-- Sales at the till have output tax in the ledger and had no tax document, so a tax period with
-- them could not be locked. A company that may report its retail sales in total says so with its
-- identity, from a day on; each ticket gets a record without a tax invoice number then. Nothing
-- changes for others. The programs of the earlier release go on as before.
--
-- completed_at is the day of the sale for the ledger and for tax. It is empty for tickets of earlier
-- releases, which count on the day that they were made.
ALTER TABLE pos_tickets ADD COLUMN completed_at TIMESTAMPTZ;
ALTER TABLE company_tax_identities ADD COLUMN retail_in_total BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE tax_documents DROP CONSTRAINT tax_documents_source_type_check;
ALTER TABLE tax_documents ADD CONSTRAINT tax_documents_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE', 'POS_TICKET'));
ALTER TABLE tax_capture_outbox DROP CONSTRAINT tax_capture_outbox_source_type_check;
ALTER TABLE tax_capture_outbox ADD CONSTRAINT tax_capture_outbox_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE', 'AP_PAYMENT', 'POS_TICKET'));

CREATE FUNCTION enqueue_pos_ticket_tax_capture() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO tax_capture_outbox (source_type, source_id, actor_id)
    SELECT 'POS_TICKET', NEW.id, NEW.created_by FROM company_tax_identities t
    WHERE t.company_id = NEW.company_id AND t.retail_in_total AND t.effective_from <= CURRENT_DATE AND (t.effective_to IS NULL OR t.effective_to >= CURRENT_DATE)
    ON CONFLICT (source_type, source_id) DO NOTHING;
    RETURN NEW;
END;
$$;
CREATE TRIGGER trg_pos_ticket_tax_capture AFTER UPDATE OF status ON pos_tickets
    FOR EACH ROW WHEN (NEW.status = 'COMPLETED' AND OLD.status <> 'COMPLETED' AND NEW.tax_amount > 0) EXECUTE FUNCTION enqueue_pos_ticket_tax_capture();
