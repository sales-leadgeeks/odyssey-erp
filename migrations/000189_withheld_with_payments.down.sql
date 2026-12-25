-- Not possible once something was withheld: the earlier release would take it for money.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ap_payment_allocations WHERE withheld <> 0) THEN
        RAISE EXCEPTION 'tax was withheld from payments; the earlier release cannot tell it from money';
    END IF;
END $$;
DROP INDEX idx_ap_invoice_lines_grn_line;
DROP VIEW ap_invoice_withholding;
CREATE FUNCTION enqueue_ap_payment_tax_capture() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO tax_capture_outbox(source_type, source_id, actor_id)
    SELECT 'AP_PAYMENT', p.id, p.created_by
    FROM ap_payments p
    JOIN ap_invoices i ON i.id = NEW.ap_invoice_id
    JOIN tax_withholding_types w ON w.id = i.withholding_type_id AND w.recognition_event = 'PAYMENT'
    WHERE p.id = NEW.ap_payment_id AND p.reverses_id IS NULL
    ON CONFLICT (source_type, source_id) DO NOTHING;
    RETURN NEW;
END;
$$;
CREATE TRIGGER trg_ap_payment_tax_capture AFTER INSERT ON ap_payment_allocations
FOR EACH ROW EXECUTE FUNCTION enqueue_ap_payment_tax_capture();
ALTER TABLE ap_payment_allocations DROP COLUMN withheld;
