-- Customer payments now post a journal, cash against receivables, and need an
-- account for each side. Receivables are those of the invoices; cash is that of
-- the supplier payments, else that of the point of sale.
--
-- Read-only checks. Accounts that are still missing afterwards; until they are
-- mapped a customer payment is refused:
--   SELECT k FROM (VALUES ('ar.payment.ar'), ('ar.payment.cash')) AS needed(k)
--   WHERE NOT EXISTS (SELECT 1 FROM account_mappings WHERE module = 'AR' AND key = k);
-- Payments of earlier releases, which have no journal and get none here; correct
-- cash and receivables with a manual journal:
--   SELECT c.company_id, COUNT(*), SUM(p.amount) FROM ar_payments p
--   JOIN ar_invoices i ON i.id = p.ar_invoice_id JOIN customers c ON c.id = i.customer_id
--   WHERE NOT EXISTS (SELECT 1 FROM journal_entries e WHERE e.source_module = 'AR.PAYMENT' AND e.memo = 'AR Payment ' || p.number)
--   GROUP BY c.company_id;
INSERT INTO account_mappings (module, key, account_id)
SELECT 'AR', 'ar.payment.ar', account_id FROM account_mappings WHERE module = 'AR' AND key = 'ar.invoice.ar'
ON CONFLICT (module, key) DO NOTHING;

INSERT INTO account_mappings (module, key, account_id)
SELECT 'AR', 'ar.payment.cash', account_id FROM account_mappings
WHERE (module, key) IN (('AP', 'ap.payment.cash'), ('POS', 'pos.cash'))
ORDER BY module LIMIT 1
ON CONFLICT (module, key) DO NOTHING;
