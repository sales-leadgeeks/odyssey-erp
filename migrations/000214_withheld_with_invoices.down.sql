-- What was withheld with invoices stays: the checks of before hold for new rows only.
CREATE OR REPLACE VIEW ap_invoice_withholding AS
SELECT i.id AS ap_invoice_id, COALESCE(i.company_id, s.company_id) AS company_id, i.currency, i.subtotal, i.total, b.balance,
    w.id AS withholding_type_id, w.code, w.name, w.article, w.rate_bps, v.effective_from, v.effective_to,
    LEAST(ROUND(b.balance * w.rate_bps::numeric * i.subtotal / (10000::numeric * i.total), CASE WHEN i.currency = 'IDR' THEN 0 ELSE 2 END), b.balance) AS due
FROM ap_invoices i
JOIN suppliers s ON s.id = i.supplier_id
JOIN tax_withholding_types w ON w.id = i.withholding_type_id AND w.recognition_event = 'PAYMENT'
JOIN tax_rule_versions v ON v.id = w.rule_version_id AND v.reviewed_at IS NOT NULL
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(d.amount) FROM ap_debit_note_allocations d WHERE d.ap_invoice_id = i.id), 0) AS balance) b
WHERE i.total > 0;

DROP FUNCTION withholding_rate_bps(TEXT, INTEGER, INTEGER);

ALTER TABLE ap_payment_allocations DROP CONSTRAINT ap_payment_allocations_withheld_check;
ALTER TABLE ap_payment_allocations ADD CONSTRAINT ap_payment_allocations_withheld_check
    CHECK (withheld = 0 OR SIGN(withheld) = SIGN(amount) AND ABS(withheld) < ABS(amount)) NOT VALID;
ALTER TABLE ap_payments DROP CONSTRAINT ap_payments_amount_check;
ALTER TABLE ap_payments ADD CONSTRAINT ap_payments_amount_check CHECK (amount > 0 OR amount < 0 AND (reverses_id IS NOT NULL OR refunds_id IS NOT NULL)) NOT VALID;

ALTER TABLE tax_withholding_types DROP COLUMN no_tax_id_rate_bps;
