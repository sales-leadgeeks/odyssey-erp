-- The earlier release cannot tell a reversal from a payment, so there must be none.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_payments WHERE reverses_id IS NOT NULL) OR EXISTS (SELECT 1 FROM ap_payments WHERE reverses_id IS NOT NULL) THEN
        RAISE EXCEPTION 'payments have been reversed; the earlier release would count them twice';
    END IF;
END $$;

DROP TRIGGER trg_update_invoice_status_on_note ON ar_credit_note_allocations;
CREATE OR REPLACE FUNCTION update_invoice_status_on_payment()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    invoice_total NUMERIC;
    total_paid NUMERIC;
BEGIN
    SELECT total INTO invoice_total FROM ar_invoices WHERE id = NEW.ar_invoice_id;
    SELECT COALESCE(SUM(amount), 0) INTO total_paid 
    FROM ar_payment_allocations WHERE ar_invoice_id = NEW.ar_invoice_id;
    
    IF total_paid >= invoice_total THEN
        UPDATE ar_invoices SET status = 'PAID', updated_at = NOW() 
        WHERE id = NEW.ar_invoice_id AND status = 'POSTED';
    END IF;
    
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION enqueue_ap_payment_tax_capture()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    INSERT INTO tax_capture_outbox(source_type,source_id,actor_id)
    SELECT 'AP_PAYMENT',p.id,p.created_by
    FROM ap_payments p
    JOIN ap_invoices i ON i.id=NEW.ap_invoice_id
    JOIN tax_withholding_types w ON w.id=i.withholding_type_id AND w.recognition_event='PAYMENT'
    WHERE p.id=NEW.ap_payment_id
    ON CONFLICT(source_type,source_id) DO NOTHING;
    RETURN NEW;
END;
$function$;

ALTER TABLE ar_credit_note_allocations DROP COLUMN rounding;
ALTER TABLE ap_debit_note_allocations DROP COLUMN rounding;
ALTER TABLE ap_payment_allocations DROP COLUMN rounding;
ALTER TABLE ar_payment_allocations DROP COLUMN rounding, DROP CONSTRAINT ar_payment_allocations_amount_check, ADD CONSTRAINT ar_payment_allocations_amount_check CHECK (amount > 0);
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_amount_check, DROP COLUMN reverses_id, ADD CONSTRAINT ap_payments_amount_check CHECK (amount > 0);
ALTER TABLE ar_payments DROP CONSTRAINT ar_payments_amount_check, DROP COLUMN reverses_id, ADD CONSTRAINT ar_payments_amount_check CHECK (amount > 0);
