-- What is withheld from a supplier for tax is decided and posted with the payment. An allocation
-- is what the invoice is settled by: the money that left, and what was withheld of it.
ALTER TABLE ap_payment_allocations ADD COLUMN withheld NUMERIC(20,2) NOT NULL DEFAULT 0;
ALTER TABLE ap_payment_allocations ADD CONSTRAINT ap_payment_allocations_withheld_check CHECK (withheld = 0 OR (SIGN(withheld) = SIGN(amount) AND ABS(withheld) < ABS(amount))) NOT VALID;
ALTER TABLE ap_payment_allocations VALIDATE CONSTRAINT ap_payment_allocations_withheld_check;

-- The queue recorded it afterwards, without telling the ledger. Payments that are waiting in it
-- were made in full and are still recorded that way.
DROP TRIGGER trg_ap_payment_tax_capture ON ap_payment_allocations;
DROP FUNCTION enqueue_ap_payment_tax_capture();

-- What has to be withheld of the rest of an invoice. Only rules that somebody has reviewed, and
-- that hold when an invoice is paid.
CREATE VIEW ap_invoice_withholding AS
SELECT i.id AS ap_invoice_id, COALESCE(i.company_id, s.company_id) AS company_id, i.currency, i.subtotal, i.total, b.balance,
    w.id AS withholding_type_id, w.code, w.name, w.article, w.rate_bps, v.effective_from, v.effective_to,
    LEAST(ROUND(b.balance * w.rate_bps * i.subtotal / (10000 * i.total), CASE WHEN i.currency = 'IDR' THEN 0 ELSE 2 END), b.balance) AS due
FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
JOIN tax_withholding_types w ON w.id = i.withholding_type_id AND w.recognition_event = 'PAYMENT'
JOIN tax_rule_versions v ON v.id = w.rule_version_id AND v.reviewed_at IS NOT NULL
CROSS JOIN LATERAL (SELECT i.total - COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id = i.id), 0)
    - COALESCE((SELECT SUM(d.amount) FROM ap_debit_note_allocations d WHERE d.ap_invoice_id = i.id), 0) AS balance) b
WHERE i.total > 0;

-- receipt_lines_kept and the lock of a debit note look for the bills of a receipt.
CREATE INDEX idx_ap_invoice_lines_grn_line ON ap_invoice_lines(grn_line_id) WHERE grn_line_id IS NOT NULL;
