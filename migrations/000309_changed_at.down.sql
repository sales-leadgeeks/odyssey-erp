-- The cursors that programs have kept mean nothing afterwards. After 5 seconds of waiting for a lock it gives up and has changed
-- nothing.
SET lock_timeout = '5s';
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['sales_orders', 'delivery_orders', 'ar_invoices', 'ar_credit_notes', 'ar_payments', 'pos', 'grns', 'ap_invoices', 'ap_payments', 'products', 'customers', 'suppliers'] LOOP
        EXECUTE format('DROP TRIGGER changed ON %I', t);
        EXECUTE format('DROP TRIGGER IF EXISTS changed_first ON %I', t);
        EXECUTE format('ALTER TABLE %I DROP COLUMN changed_at', t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY['sales_order_lines', 'delivery_order_lines', 'ar_invoice_lines', 'ar_credit_note_lines', 'ar_payment_allocations', 'ar_credit_note_allocations', 'ar_payments', 'po_lines', 'grn_lines', 'ap_invoice_lines', 'ap_payment_allocations', 'ap_debit_note_allocations', 'ap_payments'] LOOP
        EXECUTE format('DROP FUNCTION %I() CASCADE', 'note_change_by_' || t); -- with its triggers
    END LOOP;
END $$;
DROP FUNCTION note_change_of_units() CASCADE;
DROP FUNCTION note_change();
RESET lock_timeout;
