SET lock_timeout='5s';
-- The earlier release would take all of these advances for money on their account, and nobody would give the VAT back.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ar_payments WHERE vat_account_id IS NOT NULL) OR EXISTS (SELECT 1 FROM ap_payments WHERE vat_account_id IS NOT NULL) OR EXISTS (SELECT 1 FROM opening_advances WHERE vat<>0) THEN
        RAISE EXCEPTION 'there are advances with VAT (vat), which the earlier release does not know';
    END IF;
END $$;
DROP TRIGGER trg_ar_advance_tax ON ar_payments;
DROP TRIGGER trg_ap_advance_tax ON ap_payments;
DROP TRIGGER trg_ar_advance_use_tax ON ar_payment_allocations;
DROP TRIGGER trg_ap_advance_use_tax ON ap_payment_allocations;
DROP FUNCTION enqueue_advance_tax();
ALTER TABLE tax_capture_outbox DROP CONSTRAINT tax_capture_outbox_source_type_check,
    ADD CONSTRAINT tax_capture_outbox_source_type_check CHECK (source_type IN ('AR_INVOICE','AR_CREDIT_NOTE','AP_INVOICE','AP_DEBIT_NOTE','AP_PAYMENT','POS_TICKET','POS_REFUND'));
ALTER TABLE tax_documents DROP CONSTRAINT tax_documents_source_type_check,
    ADD CONSTRAINT tax_documents_source_type_check CHECK (source_type IN ('AR_INVOICE','AR_CREDIT_NOTE','AP_INVOICE','AP_DEBIT_NOTE','POS_TICKET','POS_REFUND'));
DROP TABLE advance_plans, tax_invoice_replacements;
DROP FUNCTION unused_money(DATE);
CREATE FUNCTION unused_money(as_of DATE) RETURNS TABLE (side TEXT, payment_id BIGINT, company_id BIGINT, party_id BIGINT, currency TEXT, rate NUMERIC, amount NUMERIC, advance_account_id BIGINT)
LANGUAGE sql STABLE AS $$
    SELECT 'ar'::text, p.id, c.company_id, c.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a JOIN ar_invoices n ON n.id = a.ar_invoice_id WHERE a.ar_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at::date), n.posted_at::date) <= $1), 0)),
        p.advance_account_id
    FROM ar_payments r JOIN ar_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ar_invoices i ON i.id = COALESCE(p.ar_invoice_id, (SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
    WHERE r.paid_at::date <= $1 AND (r.refunds_id IS NOT NULL OR r.on_account OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id))
    GROUP BY p.id, i.id, c.id
    UNION ALL
    SELECT 'ap'::text, p.id, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, s.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a JOIN ap_invoices n ON n.id = a.ap_invoice_id WHERE a.ap_payment_id = r.id AND GREATEST(COALESCE(a.applied_on, r.paid_at), n.posted_at::date) <= $1), 0)),
        p.advance_account_id
    FROM ap_payments r JOIN ap_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    LEFT JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
    WHERE r.paid_at <= $1 AND (r.refunds_id IS NOT NULL OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id))
    GROUP BY p.id, i.id, s.id
$$;
DROP VIEW payment_credits;
CREATE VIEW payment_credits AS
SELECT 'ar' AS side, p.id, p.number, c.id AS party_id, c.name AS party, c.company_id, COALESCE(p.currency, i.currency)::text AS currency, p.paid_at::date AS paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0) AS open,
    p.number LIKE 'PAY-ONL-%' AS by_provider, p.advance_account_id, p.sales_order_id AS order_id
FROM ar_payments p
LEFT JOIN (SELECT ar_payment_id AS id, SUM(amount) AS used, MIN(ar_invoice_id) AS invoice_id FROM ar_payment_allocations GROUP BY ar_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ar_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ar_invoices i ON i.id = COALESCE(a.invoice_id, p.ar_invoice_id) JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
WHERE (a.id IS NOT NULL OR p.on_account OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
UNION ALL
SELECT 'ap', p.id, p.number, s.id, s.name, CASE WHEN p.advance_account_id IS NULL THEN COALESCE(i.company_id, s.company_id) ELSE p.company_id END, COALESCE(p.currency, i.currency)::text, p.paid_at,
    p.amount - COALESCE(a.used, 0) + COALESCE(k.amount, 0),
    EXISTS (SELECT 1 FROM payment_settlement_effect_links l WHERE l.entity_type = 'ap_payment' AND l.entity_id = p.id::text), p.advance_account_id, p.purchase_order_id
FROM ap_payments p
LEFT JOIN (SELECT ap_payment_id AS id, SUM(amount - withheld) AS used, MIN(ap_invoice_id) AS invoice_id FROM ap_payment_allocations GROUP BY ap_payment_id) a ON a.id = p.id
LEFT JOIN (SELECT refunds_id AS id, SUM(amount) AS amount FROM ap_payments WHERE refunds_id IS NOT NULL GROUP BY refunds_id) k ON k.id = p.id
LEFT JOIN ap_invoices i ON i.id = a.invoice_id JOIN suppliers s ON s.id = CASE WHEN p.advance_account_id IS NULL THEN i.supplier_id ELSE p.supplier_id END
WHERE (a.id IS NOT NULL OR p.advance_account_id IS NOT NULL) AND p.refunds_id IS NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id = p.id);
ALTER TABLE opening_advances DROP COLUMN vat;
ALTER TABLE ar_payment_allocations DROP COLUMN vat, DROP COLUMN vat_base;
ALTER TABLE ap_payment_allocations DROP COLUMN vat, DROP COLUMN vat_base;
ALTER TABLE ar_payments DROP COLUMN vat, DROP COLUMN vat_base, DROP COLUMN vat_account_id;
ALTER TABLE ap_payments DROP COLUMN vat, DROP COLUMN vat_base, DROP COLUMN vat_account_id, DROP COLUMN tax_number;
SELECT keep_numbers_finite('ar_payments'), keep_numbers_finite('ap_payments'), keep_numbers_finite('ar_payment_allocations'), keep_numbers_finite('ap_payment_allocations'), keep_numbers_finite('opening_advances');
ALTER TABLE company_advance_settings DROP COLUMN customer_vat_from, DROP COLUMN supplier_vat_from;
RESET lock_timeout;
