-- Money that customers paid with a provider and that no invoice waits for, and what the provider gives back.
--
-- Locks: SHARE on outbox_events while two indexes are built, which reads it twice; then ACCESS EXCLUSIVE on
-- ar_payments for the new columns, which rewrite nothing, and an index of nothing.

-- What was tried ten times and waits for a person.
CREATE INDEX idx_outbox_events_parked ON outbox_events(event_type) WHERE published_at IS NULL AND publish_attempts >= 10;
-- News about one payment are handled in their order.
CREATE INDEX idx_outbox_events_of_payment ON outbox_events(aggregate_id, id) WHERE published_at IS NULL AND aggregate_type = 'PaymentIntent';

-- on_account says that a payment settled nothing when it came: a second one, or one for an invoice that was
-- voided. ar_invoice_id says which invoice the customer meant. Without it, a payment that has no allocation
-- is one of an early release, and settles the invoice that it names.
-- provider_refund is the name that a provider gives a refund, so that each is booked once.
ALTER TABLE ar_payments ADD COLUMN on_account BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN provider_refund TEXT;
CREATE UNIQUE INDEX uq_ar_payments_provider_refund ON ar_payments(refunds_id, provider_refund) WHERE provider_refund IS NOT NULL;

CREATE OR REPLACE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, i.customer_id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider
FROM ar_payments p
LEFT JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ar_invoices i ON i.id = COALESCE(a.invoice_id, p.ar_invoice_id) JOIN customers c ON c.id = i.customer_id
WHERE (a.id IS NOT NULL OR p.on_account) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, i.supplier_id, s.name, COALESCE(i.company_id, s.company_id), COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - a.used + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text)
FROM ap_payments p
JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = i.supplier_id
WHERE p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);
