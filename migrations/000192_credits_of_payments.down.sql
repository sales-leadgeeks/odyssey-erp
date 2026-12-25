-- The earlier release knows neither money that was paid back nor money that was moved later.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_payments WHERE refunds_id IS NOT NULL) OR EXISTS (SELECT 1 FROM ap_payments WHERE refunds_id IS NOT NULL) THEN
        RAISE EXCEPTION 'money of payments was paid back (refunds_id); the earlier release cannot show that';
    END IF;
    IF EXISTS (SELECT 1 FROM ar_payment_allocations WHERE applied_on IS NOT NULL) OR EXISTS (SELECT 1 FROM ap_payment_allocations WHERE applied_on IS NOT NULL) THEN
        RAISE EXCEPTION 'money of payments was moved later (applied_on); the earlier release would show it on the day of the payment';
    END IF;
END $$;
DROP VIEW invoice_balances;
DROP VIEW payment_credits;
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_amount_check, ADD CONSTRAINT ap_payments_amount_check CHECK (amount <> 0 AND (amount < 0) = (reverses_id IS NOT NULL)), DROP COLUMN refunds_id;
ALTER TABLE ar_payments DROP CONSTRAINT ar_payments_amount_check, ADD CONSTRAINT ar_payments_amount_check CHECK (amount <> 0 AND (amount < 0) = (reverses_id IS NOT NULL)), DROP COLUMN refunds_id;
ALTER TABLE ap_payment_allocations DROP COLUMN applied_on;
ALTER TABLE ar_payment_allocations DROP COLUMN applied_on;
