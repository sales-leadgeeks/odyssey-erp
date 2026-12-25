-- The earlier release takes a payment without allocations for one that settles its invoice.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_payments WHERE on_account) THEN
        RAISE EXCEPTION 'customers have paid money that no invoice waited for (on_account); the earlier release would count it as payment of an invoice';
    END IF;
END $$;
DROP INDEX idx_outbox_events_parked;
DROP INDEX idx_outbox_events_of_payment;
CREATE OR REPLACE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, i.customer_id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - a.used + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider
FROM ar_payments p
JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ar_invoices i ON i.id = a.invoice_id JOIN customers c ON c.id = i.customer_id
WHERE p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, i.supplier_id, s.name, COALESCE(i.company_id, s.company_id), COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - a.used + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text)
FROM ap_payments p
JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = i.supplier_id
WHERE p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);
DROP INDEX uq_ar_payments_provider_refund;
ALTER TABLE ar_payments DROP COLUMN provider_refund, DROP COLUMN on_account;
