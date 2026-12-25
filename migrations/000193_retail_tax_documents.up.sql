-- Sales at the till have output tax in the ledger and had no tax document, so a tax period with
-- them could not be locked. A company that may report its retail sales in total says so with its
-- identity, from a day on; each ticket gets a record without a tax invoice number then, and each
-- refund one of its own, on its own day. Nothing changes for others. The programs of the earlier release go on as before.
--
-- completed_at is the day of the sale for the ledger and for tax. It is empty for tickets of earlier
-- releases, which booked no output tax for them: they, and their refunds, have no tax record.
ALTER TABLE pos_tickets ADD COLUMN completed_at TIMESTAMPTZ;
ALTER TABLE company_tax_identities ADD COLUMN retail_in_total BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE tax_documents DROP CONSTRAINT tax_documents_source_type_check;
ALTER TABLE tax_documents ADD CONSTRAINT tax_documents_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE', 'POS_TICKET', 'POS_REFUND'));
ALTER TABLE tax_capture_outbox DROP CONSTRAINT tax_capture_outbox_source_type_check;
ALTER TABLE tax_capture_outbox ADD CONSTRAINT tax_capture_outbox_source_type_check CHECK (source_type IN ('AR_INVOICE', 'AR_CREDIT_NOTE', 'AP_INVOICE', 'AP_DEBIT_NOTE', 'AP_PAYMENT', 'POS_TICKET', 'POS_REFUND'));

CREATE FUNCTION enqueue_pos_ticket_tax_capture() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO tax_capture_outbox (source_type, source_id, actor_id)
    SELECT CASE NEW.status WHEN 'REFUNDED' THEN 'POS_REFUND' ELSE 'POS_TICKET' END, NEW.id,
           COALESCE((SELECT r.created_by FROM pos_refunds r WHERE r.ticket_id = NEW.id), NEW.created_by) FROM company_tax_identities t
    WHERE t.company_id = NEW.company_id AND t.retail_in_total AND t.effective_from <= CURRENT_DATE AND (t.effective_to IS NULL OR t.effective_to >= CURRENT_DATE)
    ON CONFLICT (source_type, source_id) DO NOTHING;
    RETURN NEW;
END;
$$;
CREATE TRIGGER trg_pos_ticket_tax_capture AFTER UPDATE OF status ON pos_tickets
    FOR EACH ROW WHEN (NEW.tax_amount > 0 AND NEW.completed_at IS NOT NULL AND (NEW.status = 'COMPLETED' AND OLD.status <> 'COMPLETED' OR NEW.status = 'REFUNDED' AND OLD.status = 'COMPLETED')) EXECUTE FUNCTION enqueue_pos_ticket_tax_capture();
