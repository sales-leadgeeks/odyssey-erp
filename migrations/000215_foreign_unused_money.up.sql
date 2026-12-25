-- Money of payments that settles no invoice, in foreign currencies too: what there is of it at the end of a day, and its
-- revaluation.
--
-- Nothing is changed in existing data. Before this release unused money in a foreign currency was not revalued; the next
-- revaluation of a period takes it in. This lists what there is:
--   SELECT u.side, u.payment_id, u.currency, u.amount FROM unused_money(CURRENT_DATE) u JOIN companies c ON c.id = u.company_id WHERE u.amount <> 0 AND u.currency <> c.base_currency;
--
-- Locks: ACCESS EXCLUSIVE on fx_revaluations, a small table; the check is only wider.

ALTER TABLE fx_revaluations DROP CONSTRAINT fx_revaluations_document_type_check;
ALTER TABLE fx_revaluations ADD CONSTRAINT fx_revaluations_document_type_check CHECK (document_type IN ('AR_INVOICE', 'AP_INVOICE', 'AR_CREDIT', 'AP_CREDIT'));

-- A payment, its refunds and what took them back belong together. A payment of an early release that never named an
-- invoice is left out, as before. rate is that of the payment, at which the ledger carries the money.
CREATE FUNCTION unused_money(as_of DATE) RETURNS TABLE (side TEXT, payment_id BIGINT, company_id BIGINT, party_id BIGINT, currency TEXT, rate NUMERIC, amount NUMERIC)
LANGUAGE sql STABLE AS $$
    SELECT 'ar'::text, p.id, c.company_id, c.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id AND COALESCE(a.applied_on, r.paid_at::date) <= $1), 0))
    FROM ar_payments r JOIN ar_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    JOIN ar_invoices i ON i.id = COALESCE(p.ar_invoice_id, (SELECT MIN(a.ar_invoice_id) FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)) JOIN customers c ON c.id = i.customer_id
    WHERE r.paid_at::date <= $1 AND (r.refunds_id IS NOT NULL OR r.on_account OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = r.id))
    GROUP BY p.id, i.id, c.id
    UNION ALL
    SELECT 'ap'::text, p.id, COALESCE(i.company_id, s.company_id), s.id, COALESCE(p.currency, i.currency)::text, COALESCE(NULLIF(p.fx_rate, 0), 1),
        SUM(r.amount - COALESCE((SELECT SUM(a.amount - a.withheld) FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id AND COALESCE(a.applied_on, r.paid_at) <= $1), 0))
    FROM ap_payments r JOIN ap_payments p ON p.id = COALESCE(r.refunds_id, r.reverses_id, r.id)
    JOIN ap_invoices i ON i.id = COALESCE(p.ap_invoice_id, (SELECT MIN(a.ap_invoice_id) FROM ap_payment_allocations a WHERE a.ap_payment_id = p.id)) JOIN suppliers s ON s.id = i.supplier_id
    WHERE r.paid_at <= $1 AND (r.refunds_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id = r.id))
    GROUP BY p.id, i.id, s.id
$$;
