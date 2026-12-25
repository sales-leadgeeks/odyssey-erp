-- Money of a payment that settles no invoice is a credit with the customer or supplier. A note for
-- an invoice that is paid already frees money of its payments; it is used for another invoice, or
-- paid back.
--
-- Locks: ACCESS EXCLUSIVE on the tables of payments and allocations, for as long as it takes to read
-- the payments once.
--
-- applied_on is the day on which money was moved to or from an invoice, empty for that of the payment.
ALTER TABLE ar_payment_allocations ADD COLUMN applied_on DATE;
ALTER TABLE ap_payment_allocations ADD COLUMN applied_on DATE;
-- refunds_id names the payment whose free money was paid back. Taking a refund back is a payment
-- that reverses it, so a positive amount can reverse something as well.
ALTER TABLE ar_payments ADD COLUMN refunds_id BIGINT REFERENCES ar_payments(id),
    DROP CONSTRAINT ar_payments_amount_check,
    ADD CONSTRAINT ar_payments_amount_check CHECK (amount > 0 OR amount < 0 AND (reverses_id IS NOT NULL OR refunds_id IS NOT NULL));
ALTER TABLE ap_payments ADD COLUMN refunds_id BIGINT REFERENCES ap_payments(id),
    DROP CONSTRAINT ap_payments_amount_check,
    ADD CONSTRAINT ap_payments_amount_check CHECK (amount > 0 OR amount < 0 AND (reverses_id IS NOT NULL OR refunds_id IS NOT NULL));
CREATE INDEX idx_ar_payments_refunds ON ar_payments(refunds_id) WHERE refunds_id IS NOT NULL;
CREATE INDEX idx_ap_payments_refunds ON ap_payments(refunds_id) WHERE refunds_id IS NOT NULL;

-- The free money of every payment of customers (ar) and to suppliers (ap). Payments of early
-- releases without any allocation settle the invoice that they name, and have none.
CREATE VIEW payment_credits AS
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

-- Every invoice with what is open of it, and what keeps money of a payment from settling it.
CREATE VIEW invoice_balances AS
SELECT 'ar' AS side, i.id, i.number, i.customer_id AS party_id, c.company_id, i.currency::text AS currency, i.status::text AS status, i.due_at,
    i.total - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id = i.id), 0) - COALESCE((SELECT SUM(n.amount) FROM ar_credit_note_allocations n WHERE n.ar_invoice_id = i.id), 0) AS balance,
    i.currency <> COALESCE(UPPER(co.base_currency), 'IDR') AS is_foreign, FALSE AS in_batch, FALSE AS tax_due
FROM ar_invoices i JOIN customers c ON c.id = i.customer_id LEFT JOIN companies co ON co.id = c.company_id
UNION ALL
SELECT 'ap', i.id, i.number, i.supplier_id, COALESCE(i.company_id, s.company_id), i.currency::text, i.status::text, i.due_at,
    i.total - COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0) - COALESCE((SELECT SUM(n.amount) FROM ap_debit_note_allocations n WHERE n.ap_invoice_id = i.id), 0),
    i.currency <> COALESCE(UPPER(co.base_currency), 'IDR'), EXISTS (SELECT 1 FROM treasury_reserved_items t WHERE t.ap_invoice_id = i.id),
    EXISTS (SELECT 1 FROM ap_invoice_withholding w WHERE w.ap_invoice_id = i.id AND w.due > 0)
FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id LEFT JOIN companies co ON co.id = COALESCE(i.company_id, s.company_id);
