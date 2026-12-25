-- A payment is taken back by another one with the opposite sign, which names it. Whatever
-- adds up payments stays right, on every day in between as well.
--
-- Read-only, before the upgrade; every row would stop it:
--   SELECT id, number, amount FROM ap_payments WHERE amount <= 0 UNION ALL SELECT id, number, amount FROM ar_payments WHERE amount <= 0;
--
-- Locks: ACCESS EXCLUSIVE on the tables of payments and allocations while their rows are read
-- once. Requests that hold one of them and want another may be cancelled as a deadlock, and so
-- may this; run it while nobody records payments, and again if it was the one.
ALTER TABLE ar_payments
    ADD COLUMN reverses_id BIGINT UNIQUE REFERENCES ar_payments(id),
    DROP CONSTRAINT ar_payments_amount_check,
    ADD CONSTRAINT ar_payments_amount_check CHECK (amount <> 0 AND (amount < 0) = (reverses_id IS NOT NULL));
ALTER TABLE ap_payments
    ADD COLUMN reverses_id BIGINT UNIQUE REFERENCES ap_payments(id),
    DROP CONSTRAINT ap_payments_amount_check,
    ADD CONSTRAINT ap_payments_amount_check CHECK (amount <> 0 AND (amount < 0) = (reverses_id IS NOT NULL));
-- rounding is what the allocation that settles an invoice in a foreign currency takes off the
-- control account on top of its own value: the cents that rounding each part would leave.
ALTER TABLE ar_credit_note_allocations ADD COLUMN rounding NUMERIC(18,2) NOT NULL DEFAULT 0;
ALTER TABLE ap_debit_note_allocations ADD COLUMN rounding NUMERIC(18,2) NOT NULL DEFAULT 0;
ALTER TABLE ap_payment_allocations ADD COLUMN rounding NUMERIC(18,2) NOT NULL DEFAULT 0;
ALTER TABLE ar_payment_allocations
    ADD COLUMN rounding NUMERIC(18,2) NOT NULL DEFAULT 0,
    DROP CONSTRAINT ar_payment_allocations_amount_check,
    ADD CONSTRAINT ar_payment_allocations_amount_check CHECK (amount <> 0);

-- Payments and credit notes settle an invoice together, whichever comes last.
CREATE OR REPLACE FUNCTION update_invoice_status_on_payment() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    settled BOOLEAN;
BEGIN
    SELECT COALESCE((SELECT SUM(amount) FROM ar_payment_allocations WHERE ar_invoice_id = i.id), 0)
         + COALESCE((SELECT SUM(amount) FROM ar_credit_note_allocations WHERE ar_invoice_id = i.id), 0) >= i.total
    INTO settled FROM ar_invoices i WHERE i.id = NEW.ar_invoice_id;

    IF settled THEN
        UPDATE ar_invoices SET status = 'PAID', updated_at = NOW()
        WHERE id = NEW.ar_invoice_id AND status = 'POSTED';
    ELSIF NEW.amount < 0 THEN
        UPDATE ar_invoices SET status = 'POSTED', updated_at = NOW()
        WHERE id = NEW.ar_invoice_id AND status = 'PAID';
    END IF;

    RETURN NEW;
END;
$$;
CREATE TRIGGER trg_update_invoice_status_on_note AFTER INSERT ON ar_credit_note_allocations
    FOR EACH ROW EXECUTE FUNCTION update_invoice_status_on_payment();

-- Invoices that a note and payments have settled so far were still shown as open.
UPDATE ar_invoices i SET status = 'PAID', updated_at = NOW()
WHERE i.status = 'POSTED' AND i.total <= COALESCE((SELECT SUM(amount) FROM ar_payment_allocations WHERE ar_invoice_id = i.id), 0)
    + COALESCE((SELECT SUM(amount) FROM ar_credit_note_allocations WHERE ar_invoice_id = i.id), 0)
    AND EXISTS (SELECT 1 FROM ar_credit_note_allocations WHERE ar_invoice_id = i.id);

-- The tax withheld with a payment is taken back with it, not withheld again.
CREATE OR REPLACE FUNCTION enqueue_ap_payment_tax_capture() RETURNS trigger LANGUAGE plpgsql AS $$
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
