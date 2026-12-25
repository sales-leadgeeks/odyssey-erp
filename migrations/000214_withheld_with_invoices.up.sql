-- Tax that is withheld with the invoice, and suppliers without a tax number.
--
-- What is withheld with an invoice settles it like a payment, without money: ap_payments keeps it with an amount of
-- zero, and its allocation is withheld as a whole. Everybody who adds up allocations sees it.
--
-- Invoices of earlier releases can have a type that is withheld with the invoice. Their tax was recorded without a
-- journal; nothing changes for them. This lists them:
--   SELECT i.id, i.number, i.status, r.withheld_amount FROM ap_invoices i JOIN tax_withholding_types w ON w.id = i.withholding_type_id
--   LEFT JOIN tax_withholding_records r ON r.ap_invoice_id = i.id AND r.ap_payment_id IS NULL WHERE w.recognition_event = 'INVOICE';
--
-- Locks: ACCESS EXCLUSIVE on ap_payments, ap_payment_allocations and tax_withholding_types. The checks are looser than
-- those before, and are added without reading the tables; the last statements read them without blocking writers.

-- What is withheld from a supplier without a tax number. Without it nothing can be paid to such a supplier.
ALTER TABLE tax_withholding_types ADD COLUMN no_tax_id_rate_bps INTEGER CHECK (no_tax_id_rate_bps BETWEEN rate_bps AND 10000);

ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_amount_check;
ALTER TABLE ap_payments ADD CONSTRAINT ap_payments_amount_check CHECK (amount > 0
    OR amount < 0 AND (reverses_id IS NOT NULL OR refunds_id IS NOT NULL)
    OR amount = 0 AND method = 'WITHHOLDING' AND reverses_id IS NULL AND refunds_id IS NULL) NOT VALID;
ALTER TABLE ap_payment_allocations DROP CONSTRAINT ap_payment_allocations_withheld_check;
ALTER TABLE ap_payment_allocations ADD CONSTRAINT ap_payment_allocations_withheld_check
    CHECK (withheld = 0 OR SIGN(withheld) = SIGN(amount) AND ABS(withheld) <= ABS(amount)) NOT VALID;
ALTER TABLE ap_payments VALIDATE CONSTRAINT ap_payments_amount_check;
ALTER TABLE ap_payment_allocations VALIDATE CONSTRAINT ap_payment_allocations_withheld_check;

-- As before, but with the rate that holds for the supplier.
CREATE OR REPLACE VIEW ap_invoice_withholding AS
SELECT i.id AS ap_invoice_id, COALESCE(i.company_id, s.company_id) AS company_id, i.currency, i.subtotal, i.total, b.balance,
    w.id AS withholding_type_id, w.code, w.name, w.article, r.rate_bps, v.effective_from, v.effective_to,
    LEAST(ROUND(b.balance * r.rate_bps::numeric * i.subtotal / (10000::numeric * i.total), CASE WHEN i.currency = 'IDR' THEN 0 ELSE 2 END), b.balance) AS due
FROM ap_invoices i
JOIN suppliers s ON s.id = i.supplier_id
JOIN tax_withholding_types w ON w.id = i.withholding_type_id AND w.recognition_event = 'PAYMENT'
JOIN tax_rule_versions v ON v.id = w.rule_version_id AND v.reviewed_at IS NOT NULL
CROSS JOIN LATERAL (SELECT CASE WHEN COALESCE(s.tax_id, '') = '' THEN COALESCE(w.no_tax_id_rate_bps, w.rate_bps) ELSE w.rate_bps END AS rate_bps) r
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(d.amount) FROM ap_debit_note_allocations d WHERE d.ap_invoice_id = i.id), 0) AS balance) b
WHERE i.total > 0;
