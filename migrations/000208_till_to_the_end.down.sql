-- The release before knows one refund of a whole ticket, by the number of the ticket, and nothing of settlements. This
-- stops while there is something that it would read wrongly: goods that came back one by one, a refund with a tax record
-- of its own number, and money that was settled. It also forgets on which account card money is, so take what is on
-- its way off that account by hand before coming back to 000208.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pos_refunds r JOIN pos_tickets t ON t.id = r.ticket_id
        WHERE t.status = 'COMPLETED' OR EXISTS (SELECT 1 FROM pos_refunds o WHERE o.ticket_id = r.ticket_id AND o.id <> r.id)) THEN
        RAISE EXCEPTION 'tickets have returns of single lines, which the earlier release does not know';
    END IF;
    IF EXISTS (SELECT 1 FROM tax_documents d JOIN pos_refunds r ON r.id = d.source_id AND r.id <> r.ticket_id WHERE d.source_type = 'POS_REFUND') THEN
        RAISE EXCEPTION 'refunds have tax documents, which the earlier release looks for by ticket';
    END IF;
    IF EXISTS (SELECT 1 FROM pos_settlements WHERE undone_at IS NULL) THEN
        RAISE EXCEPTION 'money of the till was settled; take the settlements back first';
    END IF;
END $$;

DROP TRIGGER trg_pos_refund_tax_capture ON pos_refund_lines;
DROP FUNCTION enqueue_pos_refund_tax_capture();
DROP TRIGGER trg_pos_ticket_tax_capture ON pos_tickets;
CREATE OR REPLACE FUNCTION enqueue_pos_ticket_tax_capture() RETURNS trigger LANGUAGE plpgsql AS $$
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
-- What still waits to be recorded goes by ticket again.
-- Below zero first: the number of one can be that of the other's ticket.
UPDATE tax_capture_outbox o SET source_id = -r.ticket_id FROM pos_refunds r WHERE o.source_type = 'POS_REFUND' AND r.id = o.source_id AND r.id <> r.ticket_id;
UPDATE tax_capture_outbox SET source_id = -source_id WHERE source_type = 'POS_REFUND' AND source_id < 0;

ALTER TABLE pos_sessions DROP COLUMN accepted_note, DROP COLUMN accepted_at, DROP COLUMN accepted_by, DROP COLUMN closed_by;
DROP INDEX idx_pos_sessions_company;
DROP TABLE pos_refund_payments;
ALTER TABLE pos_payments DROP COLUMN settlement_id, DROP COLUMN account_id;
DROP TABLE pos_settlements;
DROP TABLE pos_refund_lines;
DROP INDEX uq_pos_refunds_request, idx_pos_refunds_ticket;
ALTER TABLE pos_refunds DROP CONSTRAINT pos_refunds_pkey, DROP COLUMN id, DROP COLUMN request;
ALTER TABLE pos_refunds ADD CONSTRAINT pos_refunds_pkey PRIMARY KEY (ticket_id);
